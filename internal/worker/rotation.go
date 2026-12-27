//go:build linux && amd64

package worker

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// A rotation receipt is an offline operator attestation from the trusted broker.
// Never accept it through the worker API or from an untrusted job.
type rotationReceipt struct {
	Version   int      `json:"version"`
	Identity  Identity `json:"identity"`
	Completed []struct {
		Assignment string `json:"assignment_id"`
		VM         string `json:"vm_id"`
	} `json:"completed"`
}

func RotateJournal(dir string, identity Identity, input io.Reader) error {
	const limit = 256 << 10
	raw, err := io.ReadAll(io.LimitReader(input, limit+1))
	var ack rotationReceipt
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	if err != nil || len(raw) > limit || d.Decode(&ack) != nil || d.Decode(new(any)) != io.EOF || ack.Version != 1 || ack.Identity != identity || len(ack.Completed) == 0 || len(ack.Completed) > MaxRecords {
		return errors.New("invalid broker receipt")
	}
	j, err := openJournal(dir, identity, true)
	if err != nil {
		return err
	}
	defer j.Close()
	return j.rotate(ack, time.Now())
}

func (j *Journal) rotate(ack rotationReceipt, now time.Time) error {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.lock == nil || j.poisoned {
		return ErrUncertain
	}
	next := j.data.Identity
	next.Generation++
	if next.Generation == 0 || ack.Identity != j.data.Identity || len(ack.Completed) != len(j.data.Records) || len(ack.Completed) == 0 {
		return ErrFenced
	}
	done := map[string]bool{}
	for _, item := range ack.Completed {
		r, ok := j.data.Records[item.Assignment]
		if !ok || r.Request.Identity != ack.Identity || r.Request.VMID != item.VM || done[item.VM] || r.State != Terminal || r.CompletedAt.IsZero() || !now.After(r.CompletedAt.Add(10*time.Minute)) {
			return errors.New("incomplete, uncertain or recent reservation")
		}
		done[item.VM] = true
	}
	for _, name := range []string{"vms", "records", "logs"} {
		path := filepath.Join(j.dir, name)
		info, err := os.Lstat(path)
		if name == "records" && os.IsNotExist(err) {
			continue
		}
		if err != nil || !ownedPrivate(info, false) {
			return errors.New("invalid runtime directory")
		}
		files, err := os.ReadDir(path)
		if err != nil || name != "logs" && len(files) > 0 {
			return errors.New("runtime cleanup or standalone reconciliation pending")
		}
		if name == "logs" {
			// Keep unrelated warm VM diagnostics. Sync removals before retiring their
			// owners, so interruption leaves either retryable tombstones or a clean log set.
			for _, file := range files {
				info, err := file.Info()
				if err != nil || !logNamePattern.MatchString(file.Name()) || !ownedPrivate(info, true) {
					return errors.New("unrecognized diagnostic")
				}
				if done[strings.SplitN(file.Name(), ".", 2)[0]] {
					if err = os.Remove(filepath.Join(path, file.Name())); err != nil {
						return errors.New("diagnostic cleanup failed")
					}
				}
			}
			f, err := os.Open(path)
			if err != nil {
				return err
			}
			err = f.Sync()
			f.Close()
			if err != nil {
				return err
			}
		}
	}
	return j.commit(snapshot{Version: rotatedVersion, Identity: next, Records: map[string]Record{}})
}
