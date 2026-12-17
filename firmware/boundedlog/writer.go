// Package boundedlog keeps device diagnostics within a fixed storage budget.
package boundedlog

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
)

const maxBytes = 1024 * 1024
const backups = 3

type Writer struct {
	mu        sync.Mutex
	name      string
	directory func() string
	limit     int64
}

// New selects persistent storage only while UDISK is mounted. A write failure
// discards diagnostics so a full or unavailable disk cannot stop a child process.
func New(name string) *Writer {
	return &Writer{name: name, directory: logDirectory, limit: maxBytes}
}

func logDirectory() string {
	data, err := os.ReadFile("/proc/self/mountinfo")
	if err == nil {
		for _, line := range strings.Split(string(data), "\n") {
			fields := strings.Fields(line)
			if len(fields) > 4 && fields[4] == "/mnt/UDISK" {
				return "/mnt/UDISK/nanodo-logs"
			}
		}
	}
	return "/tmp/nanodo-logs"
}

func (w *Writer) Write(data []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	length := len(data)
	dir := w.directory()
	if w.write(dir, data) != nil && dir != "/tmp/nanodo-logs" {
		_ = w.write("/tmp/nanodo-logs", data)
	}
	return length, nil
}

func (w *Writer) write(dir string, data []byte) error {
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	path := filepath.Join(dir, w.name)
	limit := w.limit
	if dir == "/tmp/nanodo-logs" {
		limit = 64 * 1024
	}
	for len(data) > 0 {
		size := int64(0)
		info, err := os.Stat(path)
		if err == nil {
			size = info.Size()
		} else if !os.IsNotExist(err) {
			return err
		}
		if size >= limit {
			if err := rotate(path); err != nil {
				return err
			}
			size = 0
		}
		count := int64(len(data))
		if count > limit-size {
			count = limit - size
		}
		f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
		if err != nil {
			return err
		}
		n, writeErr := f.Write(data[:count])
		closeErr := f.Close()
		if writeErr != nil {
			return writeErr
		}
		if closeErr != nil {
			return closeErr
		}
		data = data[n:]
	}
	return nil
}

func rotate(path string) error {
	for index := backups; index >= 1; index-- {
		old := path
		if index > 1 {
			old += "." + strconv.Itoa(index-1)
		}
		next := path + "." + strconv.Itoa(index)
		if err := os.Remove(next); err != nil && !os.IsNotExist(err) {
			return err
		}
		if err := os.Rename(old, next); err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	return nil
}
