package collector

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/lsparey/simple-logging/internal/storage"
)

const (
	podRestartedPrefix       = "--- pod restarted at "
	containerRestartedPrefix = "--- container restarted at "

	// resumeOverlap is how far before the last stored line a stream starts
	// reading again. Lines in the overlap are compared with the stored ones,
	// so neither lines sharing a timestamp nor lines written slightly out of
	// order (stdout and stderr are stamped separately) are lost or repeated.
	resumeOverlap = time.Second

	// resumeWindow is how much of a file is read at a time when looking for
	// the place to resume.
	resumeWindow = 64 * 1024
)

// resumePoint is where a container's stored log ends, so that a new stream
// can carry on from there instead of losing what was logged in between.
type resumePoint struct {
	// from is a whole second, as the Kubernetes log API's SinceTime is.
	// Every line before it is already stored.
	from time.Time
	// stored counts the stored lines from then on.
	stored map[string]int
}

// skip reports whether line, stamped ts, is already stored. A nil resumePoint
// skips nothing.
func (r *resumePoint) skip(ts time.Time, line string) bool {
	if r == nil {
		return false
	}
	if ts.Before(r.from) {
		return true
	}
	line = storage.CapLine(line)
	if r.stored[line] == 0 {
		return false
	}
	r.stored[line]--
	return true
}

// receivedLines tracks the end of what one API stream delivered, for the next
// stream to resume from. The zero value is ready to use.
type receivedLines struct {
	second time.Time // the latest second any line is stamped with
	lines  map[string]int
}

func (l *receivedLines) add(ts time.Time, line string) {
	second := ts.Truncate(time.Second)
	if l.lines == nil || second.After(l.second) {
		l.second, l.lines = second, map[string]int{}
	}
	if !ts.Before(l.second) {
		l.lines[storage.CapLine(line)]++
	}
}

// resumeAfter returns where the next stream should resume, given that this
// one resumed from previous. Lines previous knew of are kept: this stream may
// have ended before it had repeated them all.
func (l *receivedLines) resumeAfter(previous *resumePoint) *resumePoint {
	if l.lines == nil {
		return previous
	}
	next := &resumePoint{from: l.second, stored: maps.Clone(l.lines)}
	if previous != nil {
		for line, n := range previous.stored {
			stamp, _, _ := strings.Cut(line, " ")
			if ts, err := time.Parse(time.RFC3339Nano, stamp); err == nil && !ts.Before(next.from) {
				next.stored[line] = max(next.stored[line], n)
			}
		}
	}
	return next
}

// clone returns a copy whose skip calls don't affect r.
func (r *resumePoint) clone() *resumePoint {
	if r == nil {
		return nil
	}
	return &resumePoint{from: r.from, stored: maps.Clone(r.stored)}
}

// loadResumePoint finds where the stored log of a container ends. It returns
// nil if nothing is stored. Only the end of the log is read.
//
// Restart separators carry the collector's clock rather than a source
// timestamp, so they only count when there is nothing else.
func loadResumePoint(logsRoot, namespace, pod, container string) (*resumePoint, error) {
	segments, err := storage.ListSegments(logsRoot, namespace, pod, container)
	if err != nil {
		return nil, err
	}
	sort.Strings(segments)

	prefix := fmt.Sprintf("[%s/%s/%s] ", namespace, pod, container)
	var last, lastSeparator time.Time
	r := &resumePoint{stored: map[string]int{}}
	for i := len(segments) - 1; i >= 0; i-- {
		path := filepath.Join(storage.ContainerDir(logsRoot, namespace, pod, container), segments[i]+".log")
		var times []time.Time
		var lines []string
		// Read more of the end of the segment until it reaches back past the
		// point to resume from.
		for window := int64(resumeWindow); ; window *= 4 {
			times, lines = times[:0], lines[:0]
			whole, err := scanTail(path, window, func(line string) {
				stamp, rest, _ := strings.Cut(line, " ")
				ts, err := time.Parse(time.RFC3339Nano, stamp)
				if err != nil {
					return
				}
				content := strings.TrimPrefix(rest, prefix)
				if strings.HasPrefix(content, podRestartedPrefix) || strings.HasPrefix(content, containerRestartedPrefix) {
					if ts.After(lastSeparator) {
						lastSeparator = ts
					}
					return
				}
				if ts.After(last) {
					last = ts
				}
				times, lines = append(times, ts), append(lines, line)
			})
			if errors.Is(err, fs.ErrNotExist) {
				break // deleted by retention meanwhile
			}
			if err != nil {
				return nil, err
			}
			r.from = last.Add(-resumeOverlap).Truncate(time.Second)
			if whole || (len(times) > 0 && times[0].Before(r.from)) {
				break
			}
		}
		for j, ts := range times {
			if !ts.Before(r.from) {
				r.stored[lines[j]]++
			}
		}
		// An older segment only matters if the overlap reaches into it.
		if day, err := storage.SegmentDate(segments[i] + ".log"); err == nil && !last.IsZero() && r.from.After(day) {
			break
		}
	}
	if last.IsZero() {
		if lastSeparator.IsZero() {
			return nil, nil
		}
		r.from = lastSeparator.Truncate(time.Second)
	}
	return r, nil
}

// scanTail calls fn for each whole line in the last window bytes of the file
// at path, and reports whether that was the whole file.
func scanTail(path string, window int64, fn func(line string)) (whole bool, err error) {
	f, err := os.Open(path)
	if err != nil {
		return false, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return false, err
	}
	start := max(info.Size()-window, 0)
	if _, err := f.Seek(start, io.SeekStart); err != nil {
		return false, err
	}
	// The first line is cut short unless the window starts at the beginning.
	var r io.Reader = f
	if start > 0 {
		br := bufio.NewReader(f)
		if _, err := br.ReadString('\n'); err != nil {
			if err == io.EOF {
				return false, nil
			}
			return false, err
		}
		r = br
	}
	scanner := storage.NewLineScanner(r)
	for scanner.Scan() {
		fn(scanner.Text())
	}
	return start == 0, scanner.Err()
}

// seekToTime moves f to the start of a line at or shortly before the first
// one stamped from or later. Lines are in time order, give or take
// resumeOverlap, so this is a binary search rather than a read of the file.
func seekToTime(f *os.File, from time.Time) error {
	info, err := f.Stat()
	if err != nil {
		return err
	}
	// The line following lo is before from; the one following hi may not be.
	lo, hi := int64(0), info.Size()
	for hi-lo > resumeWindow {
		mid := lo + (hi-lo)/2
		line, err := lineAfter(f, mid)
		if err != nil {
			return err
		}
		// An unreadable timestamp parses as now, which keeps the search on
		// the safe side of it.
		if ts, _, _ := parseCRILogLine(line); line != "" && ts.Before(from) {
			lo = mid
		} else {
			hi = mid
		}
	}
	start := lo
	if lo > 0 {
		if _, err := f.Seek(lo, io.SeekStart); err != nil {
			return err
		}
		skipped, err := bufio.NewReader(f).ReadString('\n')
		if err != nil && err != io.EOF {
			return err
		}
		start += int64(len(skipped))
	}
	_, err = f.Seek(start, io.SeekStart)
	return err
}

// lineAfter returns the first whole line starting after offset, or "" if
// there is none.
func lineAfter(f *os.File, offset int64) (string, error) {
	r := bufio.NewReader(io.NewSectionReader(f, offset, 1<<62))
	for i := 0; ; i++ {
		line, err := r.ReadString('\n')
		if err == io.EOF {
			return "", nil
		}
		if err != nil || i == 1 {
			return strings.TrimSuffix(line, "\n"), err
		}
	}
}

// tailBacklog lists the files, oldest first, that a container logged to
// before the one now open, leaving out any not written to since from: earlier
// runs' <restartCount>.log and rotated <restartCount>.log.<timestamp> files.
// The kubelet compresses all but the newest rotated file; compressed ones are
// not read.
func tailBacklog(dir string, restartCount int32, current *os.File, from time.Time) ([]string, error) {
	currentInfo, err := current.Stat()
	if err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	type logFile struct {
		run     int
		rotated string // empty for the file a run ended with
		path    string
	}
	var files []logFile
	for _, e := range entries {
		number, rest, ok := strings.Cut(e.Name(), ".log")
		run, err := strconv.Atoi(number)
		if !ok || err != nil || run > int(restartCount) {
			continue
		}
		rotated := strings.TrimPrefix(rest, ".")
		if strings.Contains(rotated, ".") || (rest != "" && rotated == rest) {
			continue // .gz, or the .tmp file it is compressed through
		}
		if run == int(restartCount) && rotated == "" {
			continue // the live file
		}
		path := filepath.Join(dir, e.Name())
		info, err := os.Stat(path)
		if err != nil || info.ModTime().Before(from) || os.SameFile(info, currentInfo) {
			continue
		}
		files = append(files, logFile{run, rotated, path})
	}
	sort.Slice(files, func(i, j int) bool {
		a, b := files[i], files[j]
		if a.run != b.run {
			return a.run < b.run
		}
		if (a.rotated == "") != (b.rotated == "") {
			return b.rotated == ""
		}
		return a.rotated < b.rotated
	})
	paths := make([]string, len(files))
	for i, f := range files {
		paths[i] = f.path
	}
	return paths, nil
}
