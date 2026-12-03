package hawkingaudit

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"

	"github.com/cockroachdb/pebble/vfs"
	"github.com/prometheus/tsdb/fileutil"
)

var reportLock sync.Mutex

type Report struct {
	path     string
	active   reportIDs
	exported reportIDs
	archived map[string]struct{}
	openDir  func(string) (vfs.File, error)
}

type reportIDs struct {
	file os.FileInfo
	seen map[string]struct{}
}

type reportID struct {
	ID string `json:"id"`
}

func NewReport(path string) *Report {
	return &Report{path: path, openDir: vfs.Default.OpenDir}
}

// Append syncs the report and its ID index before the database acknowledges
// the queued events. The report can rotate while the lock and index stay put.
func (r *Report) Append(events []Event) error {
	reportLock.Lock()
	defer reportLock.Unlock()

	dir, err := filepath.Abs(filepath.Dir(r.path))
	if err != nil {
		return err
	}
	if err := r.makeDirectory(dir); err != nil {
		return err
	}
	// Writers and rotators share this lock. Its path stays in place during
	// rotation so that copying or renaming the report can serialize with appends.
	lock, _, err := fileutil.Flock(r.path + ".lock")
	if err != nil {
		return fmt.Errorf("lock accounting audit report: %w", err)
	}
	defer lock.Release()
	file, info, err := openReportFile(r.path)
	if err != nil {
		return err
	}
	defer file.Close()
	size, activeChanged, err := r.active.load(file, info)
	if err != nil {
		return err
	}
	indexPath := r.path + ".ids"
	index, indexInfo, err := openReportFile(indexPath)
	if err != nil {
		return err
	}
	defer index.Close()
	indexSize, indexChanged, err := r.exported.load(index, indexInfo)
	if err != nil {
		return err
	}
	if activeChanged {
		r.archived = nil
	}

	syncDir := activeChanged || indexChanged
	var data, ids bytes.Buffer
	encoder := json.NewEncoder(&data)
	idEncoder := json.NewEncoder(&ids)
	for _, event := range events {
		if _, ok := r.exported.seen[event.ID]; ok {
			continue
		}
		if _, ok := r.active.seen[event.ID]; !ok {
			if r.archived == nil {
				// A previous writer may have rotated out rows before syncing
				// their IDs, or written them before the index was introduced.
				archived := make(map[string]struct{})
				if err := r.readArchives(archived); err != nil {
					return err
				}
				r.archived = archived
				syncDir = true
			}
			if _, ok := r.archived[event.ID]; !ok {
				if err := encoder.Encode(event); err != nil {
					return err
				}
				r.active.seen[event.ID] = struct{}{}
			}
		}
		if err := idEncoder.Encode(reportID{ID: event.ID}); err != nil {
			return err
		}
		r.exported.seen[event.ID] = struct{}{}
	}
	if data.Len() > 0 {
		if err := appendReportFile(r.path, info, size, data.Bytes()); err != nil {
			return err
		}
	}
	if err := errors.Join(file.Sync(), file.Close()); err != nil {
		return err
	}
	if syncDir {
		if err := r.syncDirectory(dir); err != nil {
			return err
		}
	}
	active, err := verifiedReportFile(r.path, info, size+int64(data.Len()))
	if err != nil {
		return err
	}
	// Publish IDs only after the report and its directory entry have synced.
	if ids.Len() > 0 {
		if err := appendReportFile(indexPath, indexInfo, indexSize, ids.Bytes()); err != nil {
			return err
		}
	}
	if err := errors.Join(index.Sync(), index.Close()); err != nil {
		return err
	}
	durableIndex, err := verifiedReportFile(indexPath, indexInfo, indexSize+int64(ids.Len()))
	if err != nil {
		return err
	}
	r.active.file, r.exported.file = active, durableIndex
	return nil
}

func openReportFile(path string) (*os.File, os.FileInfo, error) {
	file, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o640)
	if err != nil {
		return nil, nil, err
	}
	info, err := file.Stat()
	if err != nil {
		file.Close()
		return nil, nil, err
	}
	if !info.Mode().IsRegular() {
		file.Close()
		return nil, nil, fmt.Errorf("accounting audit file %s is not a regular file", path)
	}
	return file, info, nil
}

func (files *reportIDs) load(file *os.File, info os.FileInfo) (int64, bool, error) {
	previous := files.file
	// The next attempt reloads IDs if any write or sync fails.
	files.file = nil
	if previous != nil && os.SameFile(previous, info) && previous.Size() == info.Size() && previous.ModTime().Equal(info.ModTime()) {
		return info.Size(), false, nil
	}
	files.seen = make(map[string]struct{})
	size, err := loadReportIDs(file, files.seen)
	return size, true, err
}

func appendReportFile(path string, original os.FileInfo, size int64, data []byte) error {
	// Keep the repair descriptor writable for Truncate on Windows. Use an
	// append descriptor so a concurrent truncate cannot leave a hole.
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		return err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return err
	}
	if err := checkReportFile(original, info, size); err != nil {
		return err
	}
	_, err = file.Write(data)
	return errors.Join(err, file.Close())
}

func checkReportFile(original, active os.FileInfo, size int64) error {
	if !os.SameFile(original, active) {
		return fmt.Errorf("accounting audit report was rotated during export")
	}
	if active.Size() != size {
		return fmt.Errorf("accounting audit report size changed during export: got %d, want %d", active.Size(), size)
	}
	return nil
}

func verifiedReportFile(path string, original os.FileInfo, size int64) (os.FileInfo, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	return info, checkReportFile(original, info, size)
}

func (r *Report) makeDirectory(dir string) error {
	info, err := os.Stat(dir)
	if err == nil {
		if !info.IsDir() {
			return fmt.Errorf("accounting audit path %s is not a directory", dir)
		}
		return nil
	}
	parent := filepath.Dir(dir)
	if !errors.Is(err, os.ErrNotExist) || parent == dir {
		return err
	}
	if err := r.makeDirectory(parent); err != nil {
		return err
	}
	mkdirErr := os.Mkdir(dir, 0o750)
	if mkdirErr != nil && !errors.Is(mkdirErr, os.ErrExist) {
		return mkdirErr
	}
	err = r.syncDirectory(parent)
	if err != nil && mkdirErr == nil {
		// Leave the empty directory creation retryable after a sync error.
		return errors.Join(err, os.Remove(dir))
	}
	return err
}

func (r *Report) syncDirectory(dir string) error {
	directory, err := r.openDir(dir)
	if err != nil {
		return err
	}
	if err := errors.Join(directory.Sync(), directory.Close()); err != nil {
		return fmt.Errorf("sync accounting audit directory %s: %w", dir, err)
	}
	return nil
}

func (r *Report) readArchives(ids map[string]struct{}) error {
	dir, name := filepath.Split(r.path)
	if dir == "" {
		dir = "."
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		// Recognize numbered and dated logrotate archives and their gzip forms.
		suffix, match := strings.CutPrefix(entry.Name(), name)
		if !match || len(suffix) < 2 || (suffix[0] != '.' && suffix[0] != '-') ||
			suffix[1] < '0' || suffix[1] > '9' || !entry.Type().IsRegular() ||
			strings.ContainsRune(strings.TrimSuffix(suffix[1:], ".gz"), '.') {
			continue
		}
		path := filepath.Join(dir, entry.Name())
		if err := readArchiveIDs(path, ids); err != nil {
			return fmt.Errorf("read accounting audit archive %s: %w", path, err)
		}
	}
	return nil
}

func readArchiveIDs(path string, ids map[string]struct{}) error {
	file, err := os.Open(path)
	if err != nil {
		return err
	}
	defer file.Close()
	var source io.Reader = file
	if strings.HasSuffix(path, ".gz") {
		archive, err := gzip.NewReader(file)
		if err != nil {
			return err
		}
		defer archive.Close()
		source = archive
	}
	if _, _, err := readReportIDs(source, ids); err != nil {
		return err
	}
	if runtime.GOOS == "linux" {
		return file.Sync()
	}
	return nil
}

func loadReportIDs(file *os.File, ids map[string]struct{}) (int64, error) {
	size, torn, err := readReportIDs(file, ids)
	if err == nil && torn {
		err = file.Truncate(size)
	}
	return size, err
}

func readReportIDs(source io.Reader, ids map[string]struct{}) (int64, bool, error) {
	reader := bufio.NewReader(source)
	var complete int64
	for {
		line, err := reader.ReadBytes('\n')
		if err == io.EOF {
			return complete, len(line) != 0, nil
		}
		if err != nil {
			return 0, false, err
		}
		var event reportID
		if err := json.Unmarshal(line, &event); err != nil || event.ID == "" {
			return 0, false, fmt.Errorf("invalid accounting audit record at byte %d", complete)
		}
		complete += int64(len(line))
		ids[event.ID] = struct{}{}
	}
}
