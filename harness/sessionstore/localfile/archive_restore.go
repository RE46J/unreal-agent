package localfile

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
)

// restoreForAppend runs under the caller's existing writer lease. A crash
// between publication and removal can leave two copies. Never append until
// the gzip has been compared and retired, or it might later mask a lost log.
func restoreForAppend(base string) error {
	if _, err := os.Lstat(base + ".gz"); errors.Is(err, fs.ErrNotExist) {
		return nil
	} else if err != nil {
		return err
	}
	return restoreArchive(context.Background(), base)
}

func decodeGzip(ctx context.Context, dst io.Writer, path string, rate float64) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	z, err := gzip.NewReader(f)
	if err != nil {
		return fmt.Errorf("read %s: %w", path, err)
	}
	_, err = io.Copy(dst, newTranscriptReader(ctx, z, rate))
	if err = errors.Join(err, z.Close()); err != nil {
		return fmt.Errorf("read %s: %w", path, err)
	}
	return nil
}

func verifyPair(ctx context.Context, plain, packed string, rate float64) error {
	f, err := os.Open(plain)
	if err != nil {
		return err
	}
	defer f.Close()
	original, restored := sha256.New(), sha256.New()
	if _, err = io.Copy(original, newTranscriptReader(ctx, f, rate)); err != nil {
		return err
	}
	if err = decodeGzip(ctx, restored, packed, rate); err != nil {
		return err
	}
	if !bytes.Equal(original.Sum(nil), restored.Sum(nil)) {
		return fmt.Errorf("archive verification failed: %s and %s differ", plain, packed)
	}
	return nil
}

// prepareArchive syncs a new sibling and verifies its bytes on readback.
// A previously published pair is just verified. The caller removes a private
// temporary file on error and rechecks writer ownership before publication.
func prepareArchive(ctx context.Context, source, candidate string, compress, create bool, rate float64) error {
	if create {
		out, err := os.OpenFile(candidate, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
		if err != nil {
			return err
		}
		if compress {
			err = encodeArchive(ctx, out, source, rate)
		} else {
			err = decodeGzip(ctx, out, source, rate)
		}
		if err == nil {
			err = out.Sync()
		}
		if err = errors.Join(err, out.Close()); err != nil {
			return err
		}
	}
	if compress {
		return verifyPair(ctx, source, candidate, rate)
	}
	return verifyPair(ctx, candidate, source, rate)
}

func restoreArchive(ctx context.Context, base string) error {
	packed := base + ".gz"
	if _, err := os.Lstat(base); errors.Is(err, fs.ErrNotExist) {
		// Only the writer uses this name. Recover space left by a hard exit.
		tmp := base + ".append.tmp"
		if err = os.Remove(tmp); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		defer os.Remove(tmp)
		if err = prepareArchive(ctx, packed, tmp, false, true, 0); err != nil {
			return err
		}
		if err = os.Rename(tmp, base); err != nil {
			return err
		}
	} else if err != nil {
		return err
	} else if err = verifyPair(ctx, base, packed, 0); err != nil {
		return err
	}
	return retireArchiveCopy(packed)
}

// The target must already be synced and verified. Persist its directory
// entry before removing the source, then persist the removal too.
func retireArchiveCopy(source string) error {
	dir := filepath.Dir(source)
	if err := syncDirectory(dir); err != nil {
		return err
	}
	if err := os.Remove(source); err != nil {
		return err
	}
	return syncDirectory(dir)
}
