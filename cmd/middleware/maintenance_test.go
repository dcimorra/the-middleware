package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// The root's report is read only once the unit wrote all of it: a file
// missing, empty or cut in half is a run still going.
func TestTheSystemReportIsReadOnceWhole(t *testing.T) {
	path := filepath.Join(t.TempDir(), "maintenance.json")
	go func() {
		time.Sleep(100 * time.Millisecond)
		os.WriteFile(path, []byte(`{"started":"2026-12-06T04:00:00Z","top":[{"path":"/var","by`), 0o644)
		time.Sleep(2500 * time.Millisecond)
		os.WriteFile(path, []byte(`{"started":"2026-12-06T04:00:00Z","finished":"2026-12-06T04:03:00Z","root":true,"top":[{"path":"/var","bytes":5}]}`), 0o644)
	}()
	r, err := waitSystemReport(context.Background(), path, 20*time.Second)
	if err != nil || !r.Root || len(r.Top) != 1 || r.Top[0].Path != "/var" {
		t.Fatalf("%+v %v", r, err)
	}
	if _, err := waitSystemReport(context.Background(), filepath.Join(t.TempDir(), "none"), 10*time.Millisecond); err == nil || !strings.Contains(err.Error(), "no report") {
		t.Fatalf("a run that never wrote: %v", err)
	}
}
