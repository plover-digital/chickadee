//go:build linux || darwin

package worker

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func fillWindow(j *Journal, base int) {
	for i := 0; i < MaxRecords; i++ {
		r := fixture()
		r.AssignmentID = fmt.Sprintf("a%d", i+base)
		r.VMID = fmt.Sprintf("v%d", i+base)
		j.data.Records[r.AssignmentID] = Record{Request: r, State: Terminal, CompletedAt: time.Now().Add(-time.Hour).UTC()}
	}
}
func TestTerminalArchive(t *testing.T) {
	dir := t.TempDir()
	os.Chmod(dir, 0700)
	j := openTest(t, dir, fixture().Identity)
	fillWindow(j, 0)
	recent := j.data.Records["a3"]
	recent.CompletedAt = time.Now().UTC()
	j.data.Records["a3"] = recent
	live := j.data.Records["a4"]
	live.State = DeliveryIntent
	live.CompletedAt = time.Time{}
	j.data.Records["a4"] = live
	old := j.data.Records["a0"]
	config := &ArchiveConfig{Keep: []string{"a1"}}
	if err := j.enableArchive(config); err != nil {
		t.Fatal(err)
	}
	if j.Len() != 480 || len(j.history) != 544 || j.data.Records["a1"].State != Terminal || j.data.Records["a3"] != recent || j.data.Records["a4"] != live {
		t.Fatal("wrong window")
	}
	first := j.data.Previous
	// Exercise a second rollover on the normal reservation commit.
	for k := 1024; len(j.data.Records) < 959; k++ {
		r := fixture()
		r.AssignmentID = fmt.Sprintf("a%d", k)
		r.VMID = fmt.Sprintf("v%d", k)
		j.data.Records[r.AssignmentID] = Record{Request: r, State: Terminal, CompletedAt: time.Now().Add(-time.Hour).UTC()}
	}
	if _, err := j.Reserve(fixture()); err != nil || j.Len() != 480 {
		t.Fatal(err)
	}
	j.Close()
	j = openTest(t, dir, fixture().Identity)
	if err := j.enableArchive(config); err != nil {
		t.Fatal(err)
	}
	if got, err := j.lookup("a0"); err != nil || got != old {
		t.Fatal("lost history", err)
	}
	if got, err := j.Reserve(old.Request); err != nil || got != old {
		t.Fatal("replay", err)
	}
	other := old.Request
	other.AssignmentID = "fresh"
	if _, err := j.Reserve(other); !errors.Is(err, ErrConflict) {
		t.Fatal("VM replay")
	}
	if _, err := j.DeliverIntent(old.Request); err == nil {
		t.Fatal("credential replay")
	}
	j.Close()
	if _, err := openJournal(dir, fixture().Identity, true); err == nil {
		t.Fatal("partial rotation")
	}
	if err := os.WriteFile(filepath.Join(dir, "terminal-"+first+".json"), []byte("{}"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(dir, fixture().Identity); err == nil {
		t.Fatal("missing history accepted")
	}
}
func TestInterruptedArchive(t *testing.T) {
	dir := t.TempDir()
	os.Chmod(dir, 0700)
	j := openTest(t, dir, fixture().Identity)
	fillWindow(j, 0)
	if err := j.commit(j.clone()); err != nil {
		t.Fatal(err)
	}
	j.persist = func(snapshot) error { return errors.New("interrupted") }
	if !errors.Is(j.enableArchive(&ArchiveConfig{}), ErrUncertain) {
		t.Fatal("expected uncertain commit")
	}
	j.Close()
	j = openTest(t, dir, fixture().Identity)
	if !j.Full() || len(j.history) != 0 {
		t.Fatal("orphan treated as committed")
	}
	if err := j.enableArchive(&ArchiveConfig{}); err != nil || j.Full() {
		t.Fatal(err)
	}
}
