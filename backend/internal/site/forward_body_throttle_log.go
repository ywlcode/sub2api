package site

import (
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	forwardBodyThrottleLogQueueSize = 1024
	forwardBodyThrottleLogKeepDays  = 14
	forwardBodyThrottleLogMaxBytes  = 64 << 20
)

var beijing = time.FixedZone("Asia/Shanghai", 8*60*60)

type forwardBodyThrottleRecord struct {
	Time                 time.Time `json:"time"`
	RequestID            string    `json:"request_id,omitempty"`
	WireBytes            int64     `json:"wire_bytes"`
	UnthrottledBytes     int64     `json:"unthrottled_bytes"`
	ThrottledBytes       int64     `json:"throttled_bytes"`
	RateBitsPerSecond    int64     `json:"rate_bits_per_second"`
	ThrottleWaitMillis   int64     `json:"throttle_wait_ms"`
	Outcome              string    `json:"outcome"`
	ProxyPriority        int       `json:"proxy_priority"`
	ForwardRouteSequence uint64    `json:"route_sequence"`
}

type forwardBodyThrottleLog struct {
	dir     string
	now     func() time.Time
	records chan forwardBodyThrottleRecord
	stop    chan struct{}
	closed  atomic.Bool
	dropped atomic.Uint64
	wg      sync.WaitGroup
}

func newForwardBodyThrottleLog(dir string) (*forwardBodyThrottleLog, error) {
	if strings.TrimSpace(dir) == "" {
		dir = defaultForwardBodyThrottleLogDir()
	}
	if dir == "" {
		return nil, nil
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	logger := &forwardBodyThrottleLog{
		dir:     dir,
		now:     time.Now,
		records: make(chan forwardBodyThrottleRecord, forwardBodyThrottleLogQueueSize),
		stop:    make(chan struct{}),
	}
	logger.wg.Add(1)
	go logger.run()
	return logger, nil
}

func defaultForwardBodyThrottleLogDir() string {
	if dataDir := strings.TrimSpace(os.Getenv("DATA_DIR")); dataDir != "" {
		return filepath.Join(dataDir, "logs", "site-forward-throttle")
	}
	if info, err := os.Stat("/app/data"); err == nil && info.IsDir() {
		return "/app/data/logs/site-forward-throttle"
	}
	return ""
}

func (l *forwardBodyThrottleLog) report(record forwardBodyThrottleRecord) {
	if l == nil || l.closed.Load() {
		return
	}
	select {
	case l.records <- record:
	default:
		if l.dropped.Add(1) == 1 {
			slog.Warn("site forwarding throttle log queue full; records will be dropped")
		}
	}
}

func (l *forwardBodyThrottleLog) close() {
	if l == nil || !l.closed.CompareAndSwap(false, true) {
		return
	}
	close(l.stop)
	l.wg.Wait()
}

func (l *forwardBodyThrottleLog) run() {
	defer l.wg.Done()
	var currentDay string
	var file *os.File
	closeFile := func() {
		if file != nil {
			if err := file.Sync(); err != nil {
				slog.Warn("failed to sync site forwarding throttle log", "error", err)
			}
			if err := file.Close(); err != nil {
				slog.Warn("failed to close site forwarding throttle log", "error", err)
			}
			file = nil
		}
	}
	defer closeFile()

	write := func(record forwardBodyThrottleRecord) {
		if record.Time.IsZero() {
			record.Time = l.now()
		}
		record.Time = record.Time.In(beijing)
		day := record.Time.Format("2006-01-02")
		if day != currentDay || file == nil {
			closeFile()
			path := filepath.Join(l.dir, day+".jsonl")
			opened, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
			if err != nil {
				slog.Warn("failed to open site forwarding throttle log", "error", err)
				return
			}
			file, currentDay = opened, day
			l.prune(path, record.Time)
		}
		if err := json.NewEncoder(file).Encode(record); err != nil {
			slog.Warn("failed to write site forwarding throttle log", "error", err)
			closeFile()
		}
	}

	for {
		select {
		case record := <-l.records:
			write(record)
		case <-l.stop:
			for {
				select {
				case record := <-l.records:
					write(record)
				default:
					return
				}
			}
		}
	}
}

func (l *forwardBodyThrottleLog) prune(current string, now time.Time) {
	entries, err := os.ReadDir(l.dir)
	if err != nil {
		slog.Warn("failed to inspect site forwarding throttle logs", "error", err)
		return
	}
	type logFile struct {
		path    string
		name    string
		size    int64
		modTime time.Time
	}
	files := make([]logFile, 0, len(entries))
	cutoff := now.In(beijing).AddDate(0, 0, -forwardBodyThrottleLogKeepDays)
	var total int64
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".jsonl") {
			continue
		}
		info, statErr := entry.Info()
		if statErr != nil {
			continue
		}
		path := filepath.Join(l.dir, entry.Name())
		if path != current && info.ModTime().Before(cutoff) {
			if removeErr := os.Remove(path); removeErr != nil && !errors.Is(removeErr, os.ErrNotExist) {
				slog.Warn("failed to remove expired site forwarding throttle log", "error", removeErr)
			}
			continue
		}
		files = append(files, logFile{path: path, name: entry.Name(), size: info.Size(), modTime: info.ModTime()})
		total += info.Size()
	}
	if total <= forwardBodyThrottleLogMaxBytes {
		return
	}
	sort.Slice(files, func(i, j int) bool {
		if files[i].modTime.Equal(files[j].modTime) {
			return files[i].name < files[j].name
		}
		return files[i].modTime.Before(files[j].modTime)
	})
	for _, candidate := range files {
		if total <= forwardBodyThrottleLogMaxBytes {
			break
		}
		if candidate.path == current {
			continue
		}
		if err := os.Remove(candidate.path); err == nil || errors.Is(err, os.ErrNotExist) {
			total -= candidate.size
		} else {
			slog.Warn("failed to prune site forwarding throttle log", "error", err)
		}
	}
}
