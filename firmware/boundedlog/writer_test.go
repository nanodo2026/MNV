package boundedlog

import (
	"bytes"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"testing"
)

func TestConcurrentWritesStayBounded(t *testing.T) {
	dir := t.TempDir()
	writer := &Writer{name: "test.log", directory: func() string { return dir }, limit: 64}
	var workers sync.WaitGroup
	for index := 0; index < 8; index++ {
		workers.Add(1)
		go func() {
			defer workers.Done()
			payload := bytes.Repeat([]byte("x"), 193)
			n, err := writer.Write(payload)
			if err != nil || n != len(payload) {
				t.Errorf("Write returned %d, %v", n, err)
			}
		}()
	}
	workers.Wait()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != backups+1 {
		t.Fatalf("got %d files", len(entries))
	}
	for _, entry := range entries {
		info, err := entry.Info()
		if err != nil || info.Size() > 64 {
			t.Fatalf("oversized or unreadable file %s", entry.Name())
		}
	}
}

func TestRotationPreservesRecentData(t *testing.T) {
	dir := t.TempDir()
	writer := &Writer{name: "test.log", directory: func() string { return dir }, limit: 4}
	for _, payload := range []string{"aaaa", "bbbb", "cccc", "dddd", "eeee"} {
		if err := writer.write(dir, []byte(payload)); err != nil {
			t.Fatal(err)
		}
	}
	for index, want := range []string{"eeee", "dddd", "cccc", "bbbb"} {
		name := "test.log"
		if index > 0 {
			name += "." + strconv.Itoa(index)
		}
		data, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil || string(data) != want {
			t.Fatalf("%s: got %q, %v", name, data, err)
		}
	}
}
