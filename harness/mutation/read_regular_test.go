//go:build linux || darwin

package mutation

import (
	"bytes"
	"os"
	"testing"
)

func TestReadRegularFileSizeOnlyHintsAllocation(t *testing.T) {
	f, err := os.CreateTemp(t.TempDir(), "data")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	want := bytes.Repeat([]byte("日本語\n"), 701)
	if _, err := f.Write(want); err != nil {
		t.Fatal(err)
	}
	for _, size := range []int64{0, 1, int64(len(want)), int64(len(want) + 123), 1 << 40} {
		if _, err := f.Seek(0, 0); err != nil {
			t.Fatal(err)
		}
		got, err := readRegularFile(f, size)
		if err != nil || !bytes.Equal(got, want) {
			t.Fatalf("hint=%d, got %d bytes, err=%v", size, len(got), err)
		}
	}
}
