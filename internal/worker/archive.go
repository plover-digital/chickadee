//go:build linux || darwin

package worker

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"sort"
	"syscall"
	"time"
)

// ArchiveConfig opts a keyless worker into a bounded inventory window.
// Keep lists terminal reservations still needed in the broker's inventory.
type ArchiveConfig struct {
	Keep []string `json:"keep,omitempty"`
}

const archiveVersion = 3

var errArchive = errors.New("invalid worker history")

// Segments are immutable snapshots linked by content digest. The active
// state is the sole commit point. An interrupted write can only orphan a
// segment, never remove a replay fence from the committed chain.
func (j *Journal) loadHistory() error {
	j.history = make(map[string]Record)
	j.usedVM = make(map[string]bool)
	for _, r := range j.data.Records {
		j.usedVM[r.Request.VMID] = true
	}
	for head := j.data.Previous; head != ""; {
		if !digestPattern.MatchString(head) {
			return errArchive
		}
		f, err := privateFile(filepath.Join(j.dir, "terminal-"+head+".json"), syscall.O_RDONLY|syscall.O_NONBLOCK)
		if err != nil {
			return errArchive
		}
		raw, err := io.ReadAll(io.LimitReader(f, MaxJournalBytes+1))
		f.Close()
		if err != nil || len(raw) > MaxJournalBytes || fmt.Sprintf("%x", sha256.Sum256(raw)) != head {
			return errArchive
		}
		var part Journal
		if json.Unmarshal(raw, &part.data) != nil || part.data.Identity != j.data.Identity || part.data.Version != archiveVersion || len(part.data.Records) == 0 || part.validate() != nil {
			return errArchive
		}
		canonical, err := json.Marshal(part.data)
		if err != nil || !bytes.Equal(raw, canonical) {
			return errArchive
		}
		for id, r := range part.data.Records {
			_, active := j.data.Records[id]
			_, seen := j.history[id]
			if active || seen || j.usedVM[r.Request.VMID] || r.State != Terminal || r.CompletedAt.IsZero() || r.Request.Identity != j.data.Identity {
				return errArchive
			}
			j.history[id] = r
			j.usedVM[r.Request.VMID] = true
		}
		head = part.data.Previous
	}
	for _, r := range j.data.Records {
		delete(j.usedVM, r.Request.VMID)
	}
	return nil
}

func (j *Journal) enableArchive(config *ArchiveConfig) error {
	if config == nil {
		if j.data.Version == archiveVersion {
			return errArchive
		}
		return nil
	}
	j.keep = map[string]bool{}
	for _, id := range config.Keep {
		if _, ok := j.data.Records[id]; !ok || j.keep[id] {
			return errArchive
		}
		j.keep[id] = true
	}
	if len(j.keep) > 64 {
		return errArchive
	}
	return j.commit(j.clone())
}

func (j *Journal) split(next *snapshot) (map[string]Record, error) {
	if j.keep == nil || len(next.Records) < 960 {
		return nil, nil
	}
	var eligible []string
	cutoff := time.Now().Add(-10 * time.Minute)
	for id, r := range next.Records {
		if r.State == Terminal && r.Request.Identity == next.Identity && !r.CompletedAt.IsZero() && r.CompletedAt.Before(cutoff) && !j.keep[id] {
			eligible = append(eligible, id)
		}
	}
	sort.Slice(eligible, func(i, k int) bool {
		a, b := next.Records[eligible[i]], next.Records[eligible[k]]
		if a.CompletedAt.Equal(b.CompletedAt) {
			return eligible[i] < eligible[k]
		}
		return a.CompletedAt.Before(b.CompletedAt)
	})
	if len(eligible) == 0 {
		return nil, nil
	}
	part := snapshot{Version: archiveVersion, Identity: next.Identity, Previous: next.Previous, Records: map[string]Record{}}
	for _, id := range eligible[:min(len(eligible), len(next.Records)-480)] {
		part.Records[id] = next.Records[id]
		delete(next.Records, id)
	}
	raw, err := json.Marshal(part)
	if err != nil || len(raw) > MaxJournalBytes {
		return nil, errArchive
	}
	head := fmt.Sprintf("%x", sha256.Sum256(raw))
	if err = j.writeFile("terminal-"+head+".json", raw); err != nil {
		return nil, err
	}
	next.Version = archiveVersion
	next.Previous = head
	return part.Records, nil
}

func (j *Journal) lookup(id string) (Record, error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.lock == nil || j.poisoned {
		return Record{}, ErrUncertain
	}
	if r, ok := j.data.Records[id]; ok {
		return r, nil
	}
	if r, ok := j.history[id]; ok {
		return r, nil
	}
	return Record{}, ErrNotFound
}

func (j *Journal) retryArchive() error {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.lock == nil || j.poisoned {
		return ErrUncertain
	}
	if len(j.data.Records) < MaxRecords {
		return nil
	}
	return j.commit(j.clone())
}
