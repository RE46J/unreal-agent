package localfile

import (
	"archive/zip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"

	"golang.org/x/sys/unix"
)

// Only the process reading fd 3 receives the passphrase. Never put it in the
// archive, command line, environment, result or the session location index.
func coldFile(path string) (*os.File, error) {
	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_CLOEXEC|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	f := os.NewFile(uintptr(fd), path)
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		f.Close()
		return nil, fmt.Errorf("expected regular file: %s", path)
	}
	return f, nil
}

func cryptCold(ctx context.Context, key string, src io.Reader, dst io.Writer, decrypt bool) error {
	pass, err := coldFile(key)
	if err != nil {
		return fmt.Errorf("open archive key: %w", err)
	}
	defer pass.Close()
	args := []string{"--no-options", "--batch", "--no-tty", "--pinentry-mode", "loopback", "--no-symkey-cache", "--passphrase-fd", "3", "--output", "-"}
	if decrypt {
		args = append(args, "--decrypt")
	} else {
		args = append(args, "--cipher-algo", "AES256", "--compress-algo", "zip", "--symmetric")
	}
	cmd := exec.CommandContext(ctx, "gpg", args...)
	cmd.Stdin, cmd.Stdout = src, dst
	cmd.ExtraFiles = []*os.File{pass}
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fmt.Errorf("archive encryption or verification failed; check GnuPG, key and input: %w", err)
	}
	return nil
}

func coldHash(ctx context.Context, f *os.File) (string, error) {
	if _, err := f.Seek(0, 0); err != nil {
		return "", err
	}
	h := sha256.New()
	if _, err := io.Copy(h, newTranscriptReader(ctx, f, 0)); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// The SBX transfer bridge addresses one ZIP by the digest of all its bytes.
func sealCold(ctx context.Context, source *os.File, storage, key string) (string, error) {
	if storage == "" {
		return "", errors.New("archive storage directory required")
	}
	tmp, err := os.CreateTemp(storage, ".unreal-export-*")
	if err != nil {
		return "", err
	}
	defer os.Remove(tmp.Name())
	defer tmp.Close()
	out := zip.NewWriter(tmp)
	member, err := out.CreateHeader(&zip.FileHeader{Name: "sealed.gpg", Method: zip.Store})
	if err != nil {
		return "", err
	}
	if _, err = source.Seek(0, 0); err != nil {
		return "", err
	}
	if err = cryptCold(ctx, key, source, member, false); err != nil {
		return "", err
	}
	if err = out.Close(); err != nil {
		return "", err
	}
	if err = tmp.Sync(); err != nil {
		return "", err
	}
	hash, err := coldHash(ctx, tmp)
	if err != nil {
		return "", err
	}
	if err = os.Link(tmp.Name(), filepath.Join(storage, hash+".zip")); err != nil {
		return "", err
	}
	return hash, syncDirectory(storage)
}

type coldWriter struct {
	dst       io.Writer
	remaining int64
}

func (w *coldWriter) Write(p []byte) (int, error) {
	if int64(len(p)) > w.remaining {
		return 0, errors.New("restored record exceeds recorded size")
	}
	n, err := w.dst.Write(p)
	w.remaining -= int64(n)
	return n, err
}

// Decrypt only a known, hash-matched bundle. ZIP names are never extracted.
func verifyCold(ctx context.Context, file, key string, ref ColdRecord, dst io.Writer) error {
	f, err := coldFile(file)
	if err != nil {
		return err
	}
	defer f.Close()
	hash, err := coldHash(ctx, f)
	if err != nil {
		return err
	}
	if hash != ref.SHA256 {
		return errors.New("archive ZIP SHA-256 mismatch")
	}
	info, err := f.Stat()
	if err != nil {
		return err
	}
	z, err := zip.NewReader(f, info.Size())
	if err != nil {
		return err
	}
	if len(z.File) != 1 || z.File[0].Name != "sealed.gpg" || z.File[0].Method != zip.Store {
		return errors.New("invalid sealed archive")
	}
	in, err := z.File[0].Open()
	if err != nil {
		return err
	}
	defer in.Close()
	h := sha256.New()
	w := coldWriter{io.MultiWriter(dst, h), ref.End.Size}
	if err = cryptCold(ctx, key, in, &w, true); err != nil {
		return err
	}
	if w.remaining != 0 || hex.EncodeToString(h.Sum(nil)) != ref.RecordSHA256 {
		return errors.New("decrypted record SHA-256 mismatch")
	}
	return nil
}
