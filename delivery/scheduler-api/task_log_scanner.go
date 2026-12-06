package schedulerapi

import (
	"bufio"
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/minio/simdjson-go"
)

// todo: maybe move to util
type taskLogScanner struct {
	taskID string
	pj     *simdjson.ParsedJson
	elem   *simdjson.Element
}

func newTaskLogScanner(taskID string) *taskLogScanner {
	return &taskLogScanner{
		taskID: taskID,
	}
}

func (s *taskLogScanner) WriteLine(
	w http.ResponseWriter,
	flusher http.Flusher,
	line []byte,
) error {
	if len(line) == 0 {
		return nil
	}

	pj, err := simdjson.Parse(line, s.pj)
	if err != nil {
		log.Printf("task log parse error: %v", err)
		return nil
	}
	s.pj = pj

	iter := pj.Iter()

	elem, err := iter.FindElement(s.elem, "task_id")
	if err != nil {
		return nil
	}
	s.elem = elem

	bts, err := elem.Iter.StringBytes()
	if err != nil {
		return nil
	}

	if string(bts) != s.taskID {
		return nil
	}

	if _, err := w.Write(line); err != nil {
		return err
	}

	if _, err := w.Write([]byte{'\n'}); err != nil {
		return err
	}

	flusher.Flush()

	return nil
}

// TODO: refactor
const (
	queueLogDir      = "/var/log/deployd_scheduler/queue"
	rotatedLogLayout = "2006-01-02T15-04-05.000"
)

func taskLogFiles(queueID string, scheduledAt time.Time) ([]string, error) {
	if queueID == "" || filepath.Base(queueID) != queueID {
		return nil, fmt.Errorf("invalid queue ID")
	}

	dir := filepath.Join(queueLogDir, queueID)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}

	type rotatedFile struct {
		path string
		at   time.Time
	}

	var rotated []rotatedFile
	var active string

	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}

		name := entry.Name()

		if name == "log.log" {
			active = filepath.Join(dir, name)
			continue
		}

		if !strings.HasPrefix(name, "log-") ||
			!strings.HasSuffix(name, ".log") {
			continue
		}

		timestamp := strings.TrimSuffix(
			strings.TrimPrefix(name, "log-"),
			".log",
		)

		at, err := time.Parse(rotatedLogLayout, timestamp)
		if err != nil {
			continue
		}

		// A rotated file represents logs written before its
		// rotation timestamp.
		if at.Before(scheduledAt) {
			continue
		}

		rotated = append(rotated, rotatedFile{
			path: filepath.Join(dir, name),
			at:   at,
		})
	}

	sort.Slice(rotated, func(i, j int) bool {
		return rotated[i].at.Before(rotated[j].at)
	})

	files := make([]string, 0, len(rotated)+1)

	for _, file := range rotated {
		files = append(files, file.path)
	}

	// The current active file is always scanned last.
	if active != "" {
		files = append(files, active)
	}

	return files, nil
}

func scanTaskLogFile(
	filename string,
	scanner *taskLogScanner,
	w http.ResponseWriter,
	flusher http.Flusher,
) error {
	f, err := os.Open(filename)
	if err != nil {
		return err
	}
	defer f.Close()

	s := bufio.NewScanner(f)

	buf := make([]byte, 4*1024)
	s.Buffer(buf, 64*1024)

	for s.Scan() {
		if err := scanner.WriteLine(w, flusher, s.Bytes()); err != nil {
			return err
		}
	}

	return s.Err()
}
