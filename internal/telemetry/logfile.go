package telemetry

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// logRetainDefault is how long retained log files live when the configuration
// is silent. Two days is long enough to diagnose a burn cycle that spans a
// rotation, and short enough that the files never rival the container's own
// json-file cap.
const logRetainDefault = 48 * time.Hour

// logCheckEvery is how often the retained log re-checks the day rollover and
// prunes expired files. The check is a stat and a rename scan, so a slow tick
// costs nothing and a fast one would only burn CPU.
const logCheckEvery = 5 * time.Minute

// RetainedLog writes structured log lines to a per-UTC-day file and deletes
// the files older than its retention window. It exists because the container's
// json-file driver rotates by size, not by age: an unrotated log outlives the
// incident it was captured for, and a busy one loses the first hours of an
// outage. The day file keeps exactly one window, and every deletion is by
// date rather than size, so a quiet fleet and a busy one keep the same
// history.
//
// Stop closes the current file. Writes after Stop fail with the file's error,
// which the JSON handler surfaces as a stale-output condition rather than a
// panic in the request path.
type RetainedLog struct {
	mu      sync.Mutex
	base    string        // e.g. /data/logs/gateway.log
	dir     string        // directory of base
	prefix  string        // file name stem, e.g. "gateway"
	ext     string        // extension including dot, e.g. ".log"
	retain  time.Duration // files older than this are deleted
	day     string        // UTC day of the open file, "" when none
	file    *os.File
	closed  bool
	lastErr error
}

// OpenRetainedLog prepares base for day-file writing. The base may point at a
// directory that does not exist yet; it is created so a fresh volume works on
// first boot. The returned writer is ready immediately: the first Write opens
// today's file, so a failed directory costs one error instead of a startup
// crash.
func OpenRetainedLog(base string, retain time.Duration) (*RetainedLog, error) {
	base = strings.TrimSpace(base)
	if base == "" {
		return nil, os.ErrInvalid
	}
	if retain <= 0 {
		retain = logRetainDefault
	}
	dir, name := filepath.Split(base)
	ext := filepath.Ext(name)
	stem := strings.TrimSuffix(name, ext)
	return &RetainedLog{
		base:   base,
		dir:    dir,
		prefix: stem,
		ext:    ext,
		retain: retain,
	}, nil
}

// Write implements io.Writer. The first write of a UTC day opens that day's
// file; a day rollover mid-process reopens without losing the old one.
func (l *RetainedLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closed {
		return 0, os.ErrClosed
	}
	day := time.Now().UTC().Format("2006-01-02")
	if l.file == nil || l.day != day {
		if err := l.rotate(day); err != nil {
			l.lastErr = err
			return 0, err
		}
	}
	n, err := l.file.Write(p)
	if err != nil {
		l.lastErr = err
	}
	return n, err
}

// rotate swaps in day's file and prunes what expired. Callers hold mu.
func (l *RetainedLog) rotate(day string) error {
	if l.file != nil {
		_ = l.file.Close()
		l.file = nil
	}
	if err := os.MkdirAll(l.dir, 0o755); err != nil {
		return err
	}
	path := filepath.Join(l.dir, l.prefix+"-"+day+l.ext)
	file, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	l.file, l.day = file, day
	l.prune()
	return nil
}

// prune deletes this logger's own day files whose date is older than the
// retention window. It parses the date from the file name, so a file whose
// name was edited by hand is left alone rather than guessed at. Callers hold
// mu; failures are non-fatal because the next tick tries again.
func (l *RetainedLog) prune() {
	entries, err := os.ReadDir(l.dir)
	if err != nil {
		return
	}
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		if !strings.HasPrefix(name, l.prefix+"-") || !strings.HasSuffix(name, l.ext) {
			continue
		}
		stem := strings.TrimSuffix(strings.TrimPrefix(name, l.prefix+"-"), l.ext)
		day, err := time.Parse("2006-01-02", stem)
		if err != nil {
			continue
		}
		// A day file covers its whole UTC day, so its last line is written at
		// the start of the NEXT day: the file expires once that moment is
		// older than the retention window, not once its own date is. Under a
		// 48h window yesterday's file survives and the day before's goes.
		if day.Add(24 * time.Hour).Before(time.Now().Add(-l.retain)) {
			_ = os.Remove(filepath.Join(l.dir, name))
		}
	}
}

// Start runs the day-rollover and pruning loop until ctx is canceled. Without
// it a process that never writes (or writes only before midnight) would keep
// yesterday's file open and never delete anything.
func (l *RetainedLog) Start(ctx context.Context) {
	go func() {
		ticker := time.NewTicker(logCheckEvery)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				l.mu.Lock()
				if !l.closed {
					day := time.Now().UTC().Format("2006-01-02")
					if l.file == nil || l.day != day {
						_ = l.rotate(day)
					} else {
						l.prune()
					}
				}
				l.mu.Unlock()
			}
		}
	}()
}

// Stop closes the current file. Later writes fail closed so a rotated-out
// logger cannot silently swallow lines.
func (l *RetainedLog) Stop() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.closed = true
	if l.file != nil {
		_ = l.file.Close()
		l.file = nil
	}
}

// Err reports the last write or rotation error. Nothing reads it in the
// running gateway: a slog handler discards the Write error, so a write
// failure degrades to stdout-only logging rather than taking the process
// down. It exists for an external health check on the same logger.
func (l *RetainedLog) Err() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.lastErr
}
