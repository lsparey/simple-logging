package api

import (
	"context"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	pb "github.com/lsparey/simple-logging/gen/simplelog/v1"
	"github.com/lsparey/simple-logging/internal/storage"
)

// TestGetWorkloadLogs_Deployment_SameTimestampPreservesOrder verifies that a burst of
// log lines from a single pod that all share an identical RFC3339 timestamp
// (e.g. rapid app startup messages) are returned in file-insertion order and
// not arbitrarily reordered by the merge heap.
func TestGetWorkloadLogs_Deployment_SameTimestampPreservesOrder(t *testing.T) {
	dir := t.TempDir()

	// Pod name follows Kubernetes convention: <deployment>-<rsHash>-<podHash>
	const deployment = "myapp"
	const pod = "myapp-abc12-xyz7890"

	const ts = "2026-05-20T10:00:00Z"
	const n = 10
	lines := make([]string, n)
	for i := range lines {
		lines[i] = fmt.Sprintf("%s [default/%s/app] startup message %d", ts, pod, i)
	}
	writeLogFile(t, dir, "default", pod, lines)

	svc := NewLogService(dir, &fakeChecker{}, &fakeChecker{})
	resp, err := call(context.Background(), svc.GetWorkloadLogs, &pb.GetWorkloadLogsRequest{
		Kind:      "Deployment",
		Namespace: "default",
		Name:      deployment,
	})
	if err != nil {
		t.Fatalf("GetWorkloadLogs: %v", err)
	}

	if len(resp.Lines) != n {
		t.Fatalf("expected %d lines, got %d", n, len(resp.Lines))
	}
	for i, got := range resp.Lines {
		if got != lines[i] {
			t.Errorf("line[%d]: got %q, want %q", i, got, lines[i])
		}
	}
}

// TestGetWorkloadLogs_Deployment_SameTimestampAcrossPodsPreservesOrder verifies that
// when two pods each emit a burst of startup messages at the same timestamp,
// the lines from each pod are returned in their original file order (i.e. the
// heap merge does not interleave lines from the same pod out of sequence).
func TestGetWorkloadLogs_Deployment_SameTimestampAcrossPodsPreservesOrder(t *testing.T) {
	dir := t.TempDir()

	const deployment = "myapp"
	podA := "myapp-abc12-aaaa1111"
	podB := "myapp-abc12-bbbb2222"

	const ts = "2026-05-20T10:00:00Z"
	const n = 5

	linesA := make([]string, n)
	for i := range linesA {
		linesA[i] = fmt.Sprintf("%s [default/%s/app] pod-a message %d", ts, podA, i)
	}
	linesB := make([]string, n)
	for i := range linesB {
		linesB[i] = fmt.Sprintf("%s [default/%s/app] pod-b message %d", ts, podB, i)
	}
	writeLogFile(t, dir, "default", podA, linesA)
	writeLogFile(t, dir, "default", podB, linesB)

	svc := NewLogService(dir, &fakeChecker{}, &fakeChecker{})
	resp, err := call(context.Background(), svc.GetWorkloadLogs, &pb.GetWorkloadLogsRequest{
		Kind:      "Deployment",
		Namespace: "default",
		Name:      deployment,
	})
	if err != nil {
		t.Fatalf("GetWorkloadLogs: %v", err)
	}

	if len(resp.Lines) != n*2 {
		t.Fatalf("expected %d lines, got %d", n*2, len(resp.Lines))
	}

	// Lines from pod-a must appear in their original order relative to each other.
	var gotA []string
	for _, l := range resp.Lines {
		if strings.Contains(l, "pod-a") {
			gotA = append(gotA, l)
		}
	}
	if len(gotA) != n {
		t.Fatalf("expected %d pod-a lines, got %d", n, len(gotA))
	}
	for i, got := range gotA {
		if got != linesA[i] {
			t.Errorf("pod-a line[%d]: got %q, want %q", i, got, linesA[i])
		}
	}

	// Lines from pod-b must appear in their original order relative to each other.
	var gotB []string
	for _, l := range resp.Lines {
		if strings.Contains(l, "pod-b") {
			gotB = append(gotB, l)
		}
	}
	if len(gotB) != n {
		t.Fatalf("expected %d pod-b lines, got %d", n, len(gotB))
	}
	for i, got := range gotB {
		if got != linesB[i] {
			t.Errorf("pod-b line[%d]: got %q, want %q", i, got, linesB[i])
		}
	}
}

// readAllPage is the straightforward version of mergedLogsPage: read every
// line, filter, sort, then cut out the page.
func readAllPage(t *testing.T, dir string, pods []string, req mergedPageRequest) (lines []string, hasMore bool) {
	t.Helper()
	var after, before int64
	if req.pageToken != "" {
		tok, err := decodeNanosToken(req.pageToken)
		if err != nil {
			t.Fatal(err)
		}
		if tok.backward {
			before = tok.nanos
		} else {
			after = tok.nanos
		}
	}
	for _, pod := range pods {
		chunks, err := podChunks(dir, "default", pod)
		if err != nil {
			t.Fatal(err)
		}
		for _, chunk := range chunks {
			data, err := os.ReadFile(chunk.path)
			if err != nil {
				t.Fatal(err)
			}
			for _, line := range strings.Split(strings.TrimSuffix(string(data), "\n"), "\n") {
				ts := parseLineTimestamp(line)
				if (req.startTime != 0 && ts.Before(time.Unix(req.startTime, 0))) ||
					(req.endTime != 0 && ts.After(time.Unix(req.endTime, 0))) ||
					(after > 0 && ts.UnixNano() <= after) ||
					(before > 0 && ts.UnixNano() >= before) {
					continue
				}
				lines = append(lines, line)
			}
		}
	}
	sort.SliceStable(lines, func(i, j int) bool {
		return parseLineTimestamp(lines[i]).Before(parseLineTimestamp(lines[j]))
	})
	size := int(req.pageSize)
	if len(lines) <= size {
		return lines, false
	}
	if req.loadLastPage || before > 0 {
		return lines[len(lines)-size:], true
	}
	return lines[:size], true
}

func TestMergedLogsPage_MatchesReadingEverything(t *testing.T) {
	const days = 5
	base := time.Date(2026, 5, 20, 0, 0, 0, 0, time.UTC)
	for seed := int64(0); seed < 60; seed++ {
		rng := rand.New(rand.NewSource(seed))
		dir := t.TempDir()
		pods := []string{"pod-a", "pod-b", "pod-c"}
		// Few distinct seconds per day, including the first and last, so equal
		// timestamps and midnight boundaries both come up often.
		seconds := []int{0, 1, 3600, 43200, 86399}
		for _, pod := range pods {
			var lines []string
			for i := range 1 + rng.Intn(40) {
				ts := base.AddDate(0, 0, rng.Intn(days)).Add(time.Duration(seconds[rng.Intn(len(seconds))]) * time.Second)
				container := []string{"app", "sidecar"}[rng.Intn(2)]
				lines = append(lines, fmt.Sprintf("%s [default/%s/%s] line %d", ts.Format(time.RFC3339Nano), pod, container, i))
			}
			writeLogFile(t, dir, "default", pod, lines)
		}
		svc := NewLogService(dir, &fakeChecker{}, &fakeChecker{})

		for range 20 {
			req := mergedPageRequest{pageSize: int32(1 + rng.Intn(30)), loadLastPage: rng.Intn(2) == 0}
			if rng.Intn(2) == 0 {
				req.startTime = base.Unix() + int64(rng.Intn(days*2))*43200
			}
			if rng.Intn(2) == 0 {
				req.endTime = base.Unix() + int64(rng.Intn(days*2))*43200
			}
			// Follow tokens for a few pages in the direction first asked for.
			for page := 0; page < 6; page++ {
				backward := req.loadLastPage
				if req.pageToken != "" {
					tok, _ := decodeNanosToken(req.pageToken)
					backward = backward || tok.backward
				}
				want, wantMore := readAllPage(t, dir, pods, req)
				got, next, prev, err := svc.mergedLogsPage(context.Background(), "default", pods, req)
				if err != nil {
					t.Fatalf("seed %d %+v: %v", seed, req, err)
				}
				if strings.Join(got, "\n") != strings.Join(want, "\n") {
					t.Fatalf("seed %d %+v:\ngot  %q\nwant %q", seed, req, got, want)
				}
				more := next
				if backward {
					more = prev
				}
				if (more != "") != wantMore {
					t.Fatalf("seed %d %+v: another page = %v, want %v", seed, req, more != "", wantMore)
				}
				if more == "" {
					break
				}
				req.pageToken, req.loadLastPage = more, false
			}
		}
	}
}

func TestMergedLogsPage_SkipsFilesThatCannotAffectThePage(t *testing.T) {
	dir := t.TempDir()
	var lines []string
	for day := 20; day <= 22; day++ {
		for i := range 5 {
			lines = append(lines, fmt.Sprintf("2026-05-%dT10:00:0%dZ [default/mypod/app] day %d line %d", day, i, day, i))
		}
	}
	writeLogFile(t, dir, "default", "mypod", lines)
	svc := NewLogService(dir, &fakeChecker{}, &fakeChecker{})
	// A line over the cap makes reading the segment fail, so a page only
	// succeeds if it never opens this one.
	unreadable := func(date string) {
		appendLine(t, filepath.Join(storage.ContainerDir(dir, "default", "mypod", "app"), date+".log"), strings.Repeat("x", storage.MaxLineBytes+2))
	}
	day := func(d int) int64 { return time.Date(2026, 5, d, 0, 0, 0, 0, time.UTC).Unix() }

	unreadable("2026-05-20")
	got, _, prev, err := svc.mergedLogsPage(context.Background(), "default", []string{"mypod"}, mergedPageRequest{pageSize: 3, loadLastPage: true})
	if err != nil {
		t.Fatalf("newest page read an old file: %v", err)
	}
	if strings.Join(got, "|") != strings.Join(lines[12:], "|") || prev == "" {
		t.Errorf("newest page = %q, prev %q", got, prev)
	}

	unreadable("2026-05-22")
	got, _, _, err = svc.mergedLogsPage(context.Background(), "default", []string{"mypod"}, mergedPageRequest{
		pageSize: 50, loadLastPage: true, startTime: day(21), endTime: day(22) - 1,
	})
	if err != nil {
		t.Fatalf("time range read a file outside it: %v", err)
	}
	if strings.Join(got, "|") != strings.Join(lines[5:10], "|") {
		t.Errorf("time range = %q, want %q", got, lines[5:10])
	}
}
