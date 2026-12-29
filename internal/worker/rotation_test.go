//go:build linux && amd64

package worker

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func rotationFixture(t *testing.T) (*Journal, Request, rotationReceipt) {
	t.Helper()
	dir := privateDir(t)
	r := fixture()
	r.VMID = "1234567890abcdef"
	j := openTest(t, dir, r.Identity)
	for _, n := range []string{"logs", "vms"} {
		if err := os.Mkdir(filepath.Join(dir, n), 0700); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := j.Reserve(r); err != nil {
		t.Fatal(err)
	}
	s := j.clone()
	v := s.Records[r.AssignmentID]
	v.State = Terminal
	v.CompletedAt = time.Now().Add(-time.Hour)
	s.Records[r.AssignmentID] = v
	if err := j.commit(s); err != nil {
		t.Fatal(err)
	}
	var a rotationReceipt
	if err := json.Unmarshal([]byte(`{"version":1,"completed":[{"assignment_id":"assignment","vm_id":"1234567890abcdef"}]}`), &a); err != nil {
		t.Fatal(err)
	}
	a.Identity = r.Identity
	return j, r, a
}
func TestRotationFence(t *testing.T) {
	j, r, a := rotationFixture(t)
	raw, _ := json.Marshal(a)
	rotate := func() error { return RotateJournal(j.dir, r.Identity, bytes.NewReader(raw)) }
	if rotate() == nil {
		t.Fatal("live journal rotated")
	}
	j.Close()
	known := filepath.Join(j.dir, "logs", r.VMID+".jsonl")
	other := filepath.Join(j.dir, "logs", "0000000000000000.qemu.log")
	for _, p := range []string{known, other} {
		if err := os.WriteFile(p, []byte("test"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := rotate(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(known); !os.IsNotExist(err) {
		t.Fatal("stale logs")
	}
	if _, err := os.Stat(other); err != nil {
		t.Fatal("removed unrelated logs")
	}
	if !errors.Is(rotate(), ErrFenced) {
		t.Fatal("replayed rotation")
	}
	if _, err := Open(j.dir, r.Identity); !errors.Is(err, ErrFenced) {
		t.Fatal("old generation accepted")
	}
	next := r.Identity
	next.Generation++
	reopened := openTest(t, j.dir, next)
	if reopened.Len() != 0 {
		t.Fatal("rotation retained records")
	}
	if _, err := reopened.Reserve(r); !errors.Is(err, ErrFenced) {
		t.Fatal("delayed reserve accepted")
	}
	r.Identity = next
	r.AssignmentID = "fresh"
	r.VMID = "fresh"
	if _, err := reopened.Reserve(r); err != nil {
		t.Fatal(err)
	}
	reopened.Close()
	if openTest(t, j.dir, next).data.Version != rotatedVersion {
		t.Fatal("lost replay fence version")
	}
}
func TestRotationRefusals(t *testing.T) {
	for _, tc := range []string{"late", "active", "partial", "wrong", "disk", "ambiguous", "standalone"} {
		t.Run(tc, func(t *testing.T) {
			j, r, a := rotationFixture(t)
			now := time.Now()
			switch tc {
			case "late":
				now = j.data.Records[r.AssignmentID].CompletedAt.Add(time.Minute)
			case "active":
				v := j.data.Records[r.AssignmentID]
				v.State = DeliveryIntent
				j.data.Records[r.AssignmentID] = v
			case "partial":
				a.Completed = nil
			case "wrong":
				a.Completed[0].VM = "other"
			case "disk", "standalone":
				dir := "vms"
				if tc == "standalone" {
					dir = "records"
				}
				if err := os.MkdirAll(filepath.Join(j.dir, dir, "pending"), 0700); err != nil {
					t.Fatal(err)
				}
			case "ambiguous":
				j.persist = func(snapshot) error { return errors.New("sync failed") }
			}
			if err := j.rotate(a, now); err == nil {
				t.Fatal("rotation accepted")
			}
			if tc == "ambiguous" && !j.poisoned {
				t.Fatal("ambiguous journal writable")
			}
			j.Close()
			if openTest(t, j.dir, r.Identity).Len() != 1 {
				t.Fatal("lost fence")
			}
		})
	}
}

func TestRotationFullJournalAndLostCommitAck(t *testing.T) {
	j, r, a := rotationFixture(t)
	s := j.clone()
	for i := 1; i < MaxRecords; i++ {
		v := s.Records[r.AssignmentID]
		v.Request.AssignmentID = fmt.Sprintf("job-%d", i)
		v.Request.VMID = fmt.Sprintf("%016x", i)
		s.Records[v.Request.AssignmentID] = v
		pair := a.Completed[0]
		pair.Assignment = v.Request.AssignmentID
		pair.VM = v.Request.VMID
		a.Completed = append(a.Completed, pair)
	}
	if err := j.commit(s); err != nil {
		t.Fatal(err)
	}
	bad := a
	bad.Completed = bad.Completed[:MaxRecords-1]
	if j.rotate(bad, time.Now()) == nil {
		t.Fatal("missing broker acknowledgement accepted")
	}
	original := j.persist
	j.persist = func(next snapshot) error {
		if err := original(next); err != nil {
			t.Fatal(err)
		}
		return errors.New("lost acknowledgement after rename")
	}
	if !errors.Is(j.rotate(a, time.Now()), ErrUncertain) {
		t.Fatal("ambiguous commit accepted")
	}
	if _, err := j.Records(); !errors.Is(err, ErrUncertain) {
		t.Fatal("journal was not poisoned")
	}
	j.Close()
	if _, err := Open(j.dir, r.Identity); !errors.Is(err, ErrFenced) {
		t.Fatal("lost generation fence")
	}
	r.Identity.Generation++
	if next := openTest(t, j.dir, r.Identity); next.Full() || next.Len() != 0 {
		t.Fatal("journal still full")
	}
}
