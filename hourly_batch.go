package logfarm

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const batchBytes = 128 * 1024
const batchDelay = 20 * time.Millisecond
const batchRetry = 200 * time.Millisecond

// BatchEvent reports a completed write attempt, rotation/retention/close failure,
// or admission blocked by a full queue. Observe must be fast and concurrency-safe;
// do not call back into the writer from Observe.
type BatchEvent struct {
	Operation string
	Records   int // complete records written by this attempt, even if Err is non-nil
	Err       error
}

// BatchShutdownError reports records still pending at the shutdown deadline.
// They may subsequently be written if the process stays alive.
type BatchShutdownError struct {
	Pending int64
	Cause   error
}

func (e *BatchShutdownError) Error() string {
	return fmt.Sprintf("logfarm shutdown: %d pending records: %v", e.Pending, e.Cause)
}
func (e *BatchShutdownError) Unwrap() error { return e.Cause }

// HourlyBatch is an opt-in asynchronous writer. Exactly one writer (batch or
// legacy) may own a pathname. Accepted means queued, not written or fsynced.
type HourlyBatch struct {
	pending       int64
	q             chan string
	closing, done chan struct{}
	mu            sync.Mutex
	closed        bool
	producers     sync.WaitGroup
	result        error
	separator     string
	observe       func(BatchEvent)
	sink          hourlySink
	write         func(*os.File, []byte) (int, error)
}

// NewHourlyBatch implements time-based hourly rotation with the legacy name
// and separator. It deliberately rejects size rotation and other periods.
func NewHourlyBatch(o Option, observe func(BatchEvent)) (*HourlyBatch, error) {
	return newHourlyBatch(o, observe, (*os.File).Write)
}
func newHourlyBatch(o Option, observe func(BatchEvent), write func(*os.File, []byte) (int, error)) (*HourlyBatch, error) {
	if o.FileName == "" || o.MoveFileType != int(MoveFileTypeHourly) || o.FileMaxLength != 0 || o.ChanBuffer < 0 || o.MaxBackupIndex < 0 {
		return nil, fmt.Errorf("logfarm: invalid options for hourly batch")
	}
	if o.Separator == "" {
		o.Separator = "|"
	}
	ext := ""
	if o.FileSuffix != "" {
		ext = "." + o.FileSuffix
	}
	l := &HourlyBatch{q: make(chan string, o.ChanBuffer), closing: make(chan struct{}), done: make(chan struct{}),
		separator: o.Separator, observe: observe, write: write, sink: hourlySink{base: o.FileName, ext: ext, keep: o.MaxBackupIndex}}
	active := l.sink.active()
	now := time.Now()
	l.sink.hour = hourStart(now)
	if fi, err := os.Lstat(active); err == nil {
		if !fi.Mode().IsRegular() {
			return nil, fmt.Errorf("logfarm: active file is not regular: %s", active)
		}
		l.sink.hour = hourStart(fi.ModTime())
	} else if !os.IsNotExist(err) {
		return nil, err
	}
	if err := l.sink.advance(now, l.emit); err != nil {
		return nil, err
	}
	go l.run()
	return l, nil
}
func (l *HourlyBatch) emit(e BatchEvent) {
	if l.observe != nil {
		l.observe(e)
	}
}

// Pending returns admitted or currently enqueuing records not fully written.
func (l *HourlyBatch) Pending() int64 { return atomic.LoadInt64(&l.pending) }
func (l *HourlyBatch) WriteLog(data []string) bool {
	l.mu.Lock()
	if l.closed {
		l.mu.Unlock()
		l.emit(BatchEvent{Operation: "rejected"})
		return false
	}
	l.producers.Add(1)
	atomic.AddInt64(&l.pending, 1)
	l.mu.Unlock()
	defer l.producers.Done()
	line := strings.Join(data, l.separator)
	select {
	case l.q <- line:
		return true
	default:
	}
	l.emit(BatchEvent{Operation: "queue_full"})
	select {
	case l.q <- line:
		return true
	case <-l.closing:
		atomic.AddInt64(&l.pending, -1)
		l.emit(BatchEvent{Operation: "rejected"})
		return false
	}
}
func (l *HourlyBatch) Stop() {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := l.Shutdown(ctx); err != nil {
		l.emit(BatchEvent{Operation: "shutdown", Err: err})
	}
}
func (l *HourlyBatch) Shutdown(ctx context.Context) error {
	l.mu.Lock()
	if !l.closed {
		l.closed = true
		close(l.closing)
		go func() { l.producers.Wait(); close(l.q) }()
	}
	l.mu.Unlock()
	select {
	case <-l.done:
		return l.result
	default:
	}
	select {
	case <-l.done:
		return l.result
	case <-ctx.Done():
		return &BatchShutdownError{Pending: l.Pending(), Cause: ctx.Err()}
	}
}

func (l *HourlyBatch) run() {
	defer close(l.done)
	ticker := time.NewTicker(batchDelay)
	defer ticker.Stop()
	// ends tracks complete record boundaries even if a write succeeds partially.
	buf := make([]byte, 0, batchBytes)
	ends := make([]int, 0, 128)
	flush := func() {
		for len(buf) > 0 {
			n, err := l.write(l.sink.file, buf)
			if n < len(buf) && err == nil {
				err = io.ErrShortWrite
			}
			complete := 0
			for complete < len(ends) && ends[complete] <= n {
				complete++
			}
			atomic.AddInt64(&l.pending, -int64(complete))
			l.emit(BatchEvent{Operation: "write", Records: complete, Err: err})
			if n == len(buf) {
				if cap(buf) > 2*batchBytes {
					buf = make([]byte, 0, batchBytes)
				} else {
					buf = buf[:0]
				}
				ends = ends[:0]
			} else if n > 0 {
				buf = buf[:copy(buf, buf[n:])]
				ends = ends[:copy(ends, ends[complete:])]
				for i := range ends {
					ends[i] -= n
				}
			}
			if err != nil && len(buf) > 0 {
				time.Sleep(batchRetry)
			}
		}
	}
	ensure := func(now time.Time) {
		if l.sink.file != nil && l.sink.inHour(now) {
			return
		}
		flush()
		for {
			if err := l.sink.advance(now, l.emit); err != nil {
				l.emit(BatchEvent{Operation: "rotate_open", Err: err})
				if l.Pending() == 0 {
					select {
					case <-l.closing:
						return
					default:
					}
				}
				time.Sleep(batchRetry)
				now = time.Now()
				continue
			}
			return
		}
	}
	for {
		select {
		case line, ok := <-l.q:
			if !ok {
				flush()
				if l.sink.file != nil {
					l.result = l.sink.close()
					if l.result != nil {
						l.emit(BatchEvent{Operation: "close", Err: l.result})
					}
				}
				return
			}
			now := time.Now()
			ensure(now)
			if len(buf) > 0 && len(buf)+len(line)+1 > batchBytes {
				flush()
				ensure(time.Now())
			}
			buf = append(buf, line...)
			buf = append(buf, '\n')
			ends = append(ends, len(buf))
			if len(buf) >= batchBytes {
				flush()
			}
		case <-ticker.C:
			flush()
			ensure(time.Now())
		}
	}
}

type hourlySink struct {
	base, ext string
	keep      int
	hour      time.Time
	file      *os.File
}

const hourLayout = "2006010215"

func hourStart(t time.Time) time.Time {
	return t.Round(0).Add(-time.Duration(t.Minute())*time.Minute - time.Duration(t.Second())*time.Second - time.Duration(t.Nanosecond()))
}
func (s *hourlySink) inHour(t time.Time) bool {
	return !t.Before(s.hour) && t.Before(s.hour.Add(time.Hour))
}
func (s *hourlySink) active() string { return s.base + s.ext }
func (s *hourlySink) close() error {
	f := s.file
	s.file = nil
	return f.Close()
}
func (s *hourlySink) advance(now time.Time, emit func(BatchEvent)) error {
	rotated := false
	if !s.inHour(now) {
		if s.file != nil {
			if err := s.close(); err != nil {
				emit(BatchEvent{Operation: "close", Err: err})
			}
		}
		path := s.active()
		fi, err := os.Lstat(path)
		if err == nil {
			if !fi.Mode().IsRegular() {
				return fmt.Errorf("logfarm: active file is not regular: %s", path)
			}
			archive := s.base + "_" + s.hour.Format(hourLayout) + s.ext
			// Link is atomic and cannot overwrite a distinct archive. Recover if an
			// earlier process stopped after linking but before unlinking the active name.
			if err = os.Link(path, archive); err != nil {
				if !os.IsExist(err) {
					return err
				}
				old, check := os.Lstat(archive)
				if check != nil || !os.SameFile(fi, old) {
					return err
				}
			}
			if err = os.Remove(path); err != nil {
				return err
			}
			rotated = true
		} else if !os.IsNotExist(err) {
			return err
		}
		s.hour = hourStart(now)
	}
	if s.file == nil {
		f, err := os.OpenFile(s.active(), os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0666)
		if err != nil {
			return err
		}
		s.file = f
	}
	if rotated && s.keep > 0 {
		if err := s.prune(); err != nil {
			emit(BatchEvent{Operation: "retention", Err: err})
		}
	}
	return nil
}
func (s *hourlySink) prune() error {
	dir := filepath.Dir(s.base)
	prefix := filepath.Base(s.base) + "_"
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	var names []string
	for _, entry := range entries {
		name := entry.Name()
		if !entry.Type().IsRegular() || !strings.HasPrefix(name, prefix) || !strings.HasSuffix(name, s.ext) {
			continue
		}
		hour := strings.TrimSuffix(strings.TrimPrefix(name, prefix), s.ext)
		if _, err := time.Parse(hourLayout, hour); err == nil {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	// Legacy prunes before rotation, so after a rotation it kept up to N+1.
	extra := len(names) - 1 - s.keep
	for i := 0; i < extra; i++ {
		if err := os.Remove(filepath.Join(dir, names[i])); err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	return nil
}
