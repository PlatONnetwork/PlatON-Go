package hawkingaudit

import (
	"bytes"
	"compress/gzip"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/cockroachdb/pebble/vfs"
	"github.com/prometheus/tsdb/fileutil"
)

func TestAccountingAuditReportRetry(t *testing.T) {
	path := filepath.Join(t.TempDir(), "audit.jsonl")
	first := Event{ID: "first", Kind: "test"}
	second := Event{ID: "second", Kind: "test"}
	if err := NewReport(path).Append([]Event{first}); err != nil {
		t.Fatal(err)
	}
	for _, partialPath := range []string{path, path + ".ids"} {
		file, err := os.OpenFile(partialPath, os.O_WRONLY|os.O_APPEND, 0o640)
		if err != nil {
			t.Fatal(err)
		}
		_, err = file.WriteString(`{"partial":`)
		if err := errors.Join(err, file.Close()); err != nil {
			t.Fatal(err)
		}
	}

	restarted := NewReport(path)
	for i := 0; i < 2; i++ {
		if err := restarted.Append([]Event{first, second}); err != nil {
			t.Fatal(err)
		}
	}
	for _, checkedPath := range []string{path, path + ".ids"} {
		data, err := os.ReadFile(checkedPath)
		if err != nil {
			t.Fatal(err)
		}
		if bytes.Count(data, []byte{'\n'}) != 2 || bytes.Contains(data, []byte("partial")) ||
			bytes.Count(data, []byte(`"id":"first"`)) != 1 || bytes.Count(data, []byte(`"id":"second"`)) != 1 {
			t.Fatalf("unexpected contents of %s: %s", checkedPath, data)
		}
	}
}

func TestAccountingAuditRepairsOpenedFileAfterRotation(t *testing.T) {
	path := filepath.Join(t.TempDir(), "audit.jsonl")
	rotated := path + ".1"
	complete := []byte("{\"id\":\"old\"}\n")
	partial := []byte("{\"partial\":")
	replacement := []byte("{\"id\":\"new-log-record\"}\n")
	if err := os.WriteFile(rotated, append(complete, partial...), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, replacement, 0o600); err != nil {
		t.Fatal(err)
	}
	oldFile, err := os.OpenFile(rotated, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer oldFile.Close()
	// The writer already opened the file that has since been rotated out.
	if size, err := loadReportIDs(oldFile, make(map[string]struct{})); err != nil || size != int64(len(complete)) {
		t.Fatalf("complete records length = %d, err = %v", size, err)
	}
	if got, err := os.ReadFile(rotated); err != nil || !bytes.Equal(got, complete) {
		t.Fatalf("rotated file = %q, err = %v", got, err)
	}
	if got, err := os.ReadFile(path); err != nil || !bytes.Equal(got, replacement) {
		t.Fatalf("active file = %q, err = %v", got, err)
	}
}

func TestAccountingAuditReportHonorsFileLock(t *testing.T) {
	path := filepath.Join(t.TempDir(), "audit.jsonl")
	lock, _, err := fileutil.Flock(path + ".lock")
	if err != nil {
		t.Fatal(err)
	}
	report := NewReport(path)
	events := []Event{{ID: "first", Kind: "test"}}
	appendErr := report.Append(events)
	if err := lock.Release(); err != nil {
		t.Fatal(err)
	}
	if appendErr == nil {
		t.Fatal("append succeeded while another writer held the file lock")
	}
	if err := report.Append(events); err != nil {
		t.Fatal(err)
	}
}

func TestAccountingAuditReportRejectsInPlaceTruncation(t *testing.T) {
	path := filepath.Join(t.TempDir(), "audit.jsonl")
	report := NewReport(path)
	truncated := false
	report.openDir = func(dir string) (vfs.File, error) {
		if !truncated {
			// This is called after the file has been written and synced.
			truncated = true
			if err := os.Truncate(path, 0); err != nil {
				return nil, err
			}
		}
		return vfs.Default.OpenDir(dir)
	}
	events := []Event{{ID: "first", Kind: "test"}}
	if err := report.Append(events); err == nil || !strings.Contains(err.Error(), "report size changed") {
		t.Fatalf("append after truncation = %v, want size error", err)
	}
	if err := report.Append(events); err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(path); err != nil || bytes.Count(data, []byte(`"id":"first"`)) != 1 {
		t.Fatalf("report after retry = %q, err = %v", data, err)
	}
}

func TestAccountingAuditReportRetriesDirectorySync(t *testing.T) {
	ancestor := t.TempDir()
	parent := filepath.Join(ancestor, "new-parent")
	dir := filepath.Join(parent, "new-report-dir")
	path := filepath.Join(dir, "audit.jsonl")
	report := NewReport(path)
	syncErr := errors.New("directory sync failed")
	var synced []string
	openDir := func(path string) (vfs.File, error) {
		file, err := vfs.Default.OpenDir(path)
		if err != nil {
			return nil, err
		}
		return reportTestDirectory{File: file, sync: func() error {
			synced = append(synced, path)
			if len(synced) == 2 && path == parent {
				return syncErr
			}
			return file.Sync()
		}}, nil
	}
	report.openDir = openDir
	events := []Event{{ID: "first", Kind: "test"}}
	if err := report.Append(events); !errors.Is(err, syncErr) {
		t.Fatalf("append = %v, want %v", err, syncErr)
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("report created before its parent entry synced: %v", err)
	}
	report = NewReport(path)
	report.openDir = openDir
	if err := report.Append(events); err != nil {
		t.Fatal(err)
	}
	wantSync := []string{ancestor, parent, parent, dir}
	if !slices.Equal(synced, wantSync) {
		t.Fatalf("directory sync order = %v, want %v", synced, wantSync)
	}
	if data, err := os.ReadFile(path); err != nil || bytes.Count(data, []byte(`"id":"first"`)) != 1 {
		t.Fatalf("report after retry = %q, err = %v", data, err)
	}
}

type reportTestDirectory struct {
	vfs.File
	sync func() error
}

func (d reportTestDirectory) Sync() error { return d.sync() }

func TestAccountingAuditReportWithTraversableAncestor(t *testing.T) {
	parent := filepath.Join(t.TempDir(), "traverse-only")
	dir := filepath.Join(parent, "data")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS == "linux" {
		if err := os.Chmod(parent, 0o111); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if err := os.Chmod(parent, 0o700); err != nil {
				t.Error(err)
			}
		})
	}
	path := filepath.Join(dir, "audit.jsonl")
	report := NewReport(path)
	report.openDir = func(path string) (vfs.File, error) {
		if path != dir {
			return nil, &os.PathError{Op: "open", Path: path, Err: os.ErrPermission}
		}
		return vfs.Default.OpenDir(path)
	}
	if err := report.Append([]Event{{ID: "first", Kind: "test"}}); err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(path); err != nil || bytes.Count(data, []byte(`"id":"first"`)) != 1 {
		t.Fatalf("report = %q, err = %v", data, err)
	}
}

func TestAccountingAuditReportReloadsSameSizeChange(t *testing.T) {
	path := filepath.Join(t.TempDir(), "audit.jsonl")
	// An existing row from before the ID index was introduced.
	if err := os.WriteFile(path, []byte("{\"id\":\"first\"}\n"), 0o640); err != nil {
		t.Fatal(err)
	}
	report := NewReport(path)
	events := []Event{{ID: "first", Kind: "test"}}
	if err := report.Append([]Event{{ID: "seed", Kind: "test"}}); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, bytes.ReplaceAll(data, []byte(`"id":"first"`), []byte(`"id":"other"`)), 0o640); err != nil {
		t.Fatal(err)
	}
	changedTime := report.active.file.ModTime().Add(time.Minute)
	if err := os.Chtimes(path, changedTime, changedTime); err != nil {
		t.Fatal(err)
	}
	if err := report.Append(events); err != nil {
		t.Fatal(err)
	}
	data, err = os.ReadFile(path)
	if err != nil || bytes.Count(data, []byte(`"id":"first"`)) != 1 || bytes.Count(data, []byte(`"id":"other"`)) != 1 {
		t.Fatalf("report = %q, err = %v", data, err)
	}
}

func TestAccountingAuditReportRecoversUnconfirmedArchive(t *testing.T) {
	path := filepath.Join(t.TempDir(), "audit.jsonl")
	report := NewReport(path)
	failSync := errors.New("directory sync failed before ID confirmation")
	report.openDir = func(string) (vfs.File, error) { return nil, failSync }
	events := []Event{{ID: "first", Kind: "test"}}
	if err := report.Append(events); !errors.Is(err, failSync) {
		t.Fatalf("append = %v, want %v", err, failSync)
	}
	data, err := os.ReadFile(path)
	if err != nil || bytes.Count(data, []byte(`"id":"first"`)) != 1 {
		t.Fatalf("report before rotation = %q, err = %v", data, err)
	}
	archive, err := os.Create(path + ".1.gz")
	if err != nil {
		t.Fatal(err)
	}
	writer := gzip.NewWriter(archive)
	_, err = writer.Write(data)
	if err := errors.Join(err, writer.Close(), archive.Sync(), archive.Close()); err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(path, 0); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path+".2.zst", []byte("unsupported archive format\n"), 0o640); err != nil {
		t.Fatal(err)
	}
	if err := NewReport(path).Append(events); err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(path); err != nil || len(data) != 0 {
		t.Fatalf("report should remain empty after archive recovery: %q, err = %v", data, err)
	}
	if ids, err := os.ReadFile(path + ".ids"); err != nil || !bytes.Equal(ids, []byte("{\"id\":\"first\"}\n")) {
		t.Fatalf("recovered ID index = %q, err = %v", ids, err)
	}
}
