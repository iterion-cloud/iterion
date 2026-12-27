package agora

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"

	"github.com/iterion-cloud/iterion/pkg/store"
)

const journalPerm = 0o600

// OpenFile answers a store whose rows are in the journal at path: one line
// per write, flushed to disk before the write answers. One process holds the
// file at a time.
//
// A last line cut short by a crash does not count: whoever wrote it never got
// an answer, and the next write goes over it. Any other line that does not read
// stops the opening, since what follows was built on it.
func OpenFile(path string) (*MemoryStore, error) {
	data, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("agora: read the journal: %w", err)
	}
	m := NewMemoryStore()
	whole := int64(0)
	for n := 1; ; n++ {
		line, rest, ended := bytes.Cut(data, []byte("\n"))
		if !ended {
			break
		}
		var c change
		if err := json.Unmarshal(line, &c); err != nil {
			return nil, fmt.Errorf("agora: line %d of the journal %s does not read: %w", n, path, err)
		}
		m.apply(c)
		whole += int64(len(line)) + 1
		data = rest
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY, journalPerm)
	if err != nil {
		return nil, fmt.Errorf("agora: open the journal: %w", err)
	}
	m.journal = &journal{path: path, file: f, size: whole}
	return m, nil
}

// Close lets go of the journal. Every write is on disk already.
func (m *MemoryStore) Close() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.journal == nil {
		return nil
	}
	return m.journal.file.Close()
}

type journal struct {
	path string
	file *os.File
	size int64
	// broken is a write that may be on disk in part. Nothing is written after
	// it: what the file holds is known again once it is opened anew.
	broken error
}

func (j *journal) append(c change) error {
	if j.broken != nil {
		return j.broken
	}
	line, err := json.Marshal(c)
	if err != nil {
		return fmt.Errorf("agora: write a change: %w", err)
	}
	line = append(line, '\n')
	_, err = j.file.WriteAt(line, j.size)
	if err == nil {
		err = j.file.Sync()
	}
	if err != nil {
		j.broken = fmt.Errorf("agora: append to the journal: %w", err)
		return j.broken
	}
	j.size += int64(len(line))
	return nil
}

// rewrite replaces the whole journal at once: what was emptied leaves the
// disk with the former file.
func (j *journal) rewrite(changes []change) error {
	if j.broken != nil {
		return j.broken
	}
	var out bytes.Buffer
	for _, c := range changes {
		if err := json.NewEncoder(&out).Encode(c); err != nil {
			return fmt.Errorf("agora: write a change: %w", err)
		}
	}
	if err := store.WriteFileAtomic(j.path, out.Bytes(), journalPerm); err != nil {
		return fmt.Errorf("agora: rewrite the journal: %w", err)
	}
	f, err := os.OpenFile(j.path, os.O_WRONLY, journalPerm)
	if err != nil {
		j.broken = fmt.Errorf("agora: open the journal again: %w", err)
		return j.broken
	}
	_ = j.file.Close()
	j.file, j.size = f, int64(out.Len())
	return nil
}
