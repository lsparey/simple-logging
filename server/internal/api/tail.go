package api

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect"

	"github.com/lsparey/simple-logging/internal/storage"

	pb "github.com/lsparey/simple-logging/gen/simplelog/v1"
)

// Live tails, used by StreamLogs and StreamWorkloadLogs. They follow the
// stored segments rather than the collector's streams, so a tail shows
// exactly what is stored.

// tailTiming holds the tail's intervals, as a LogService field so that tests
// can shorten them.
type tailTiming struct {
	// poll is how often a tail looks for new lines.
	poll time.Duration
	// discovery is how often a workload tail looks for pods that have started
	// since.
	discovery time.Duration
	// idle is how long a pod must have been stopped, and have written
	// nothing, before a workload tail stops polling it.
	idle time.Duration
}

var defaultTailTiming = tailTiming{poll: 250 * time.Millisecond, discovery: 2 * time.Second, idle: 30 * time.Second}

// segmentTail reads one container's log segments in date order, remembering
// its place so that it can be closed and picked up again.
type segmentTail struct {
	dir     string
	segment string // the segment being read ("YYYY-MM-DD"); empty before the first
	offset  int64  // the end of the last line delivered from segment

	f       *os.File
	br      *bufio.Reader
	partial strings.Builder // a line read before its newline was written
}

// drain delivers every complete line written since the last call. A newer
// segment is started only once the current one has been read to its end.
func (t *segmentTail) drain(segments []string, onLine func(string) error) (delivered bool, err error) {
	for _, segment := range segments {
		if segment < t.segment {
			continue
		}
		if segment > t.segment {
			t.close()
			t.segment, t.offset = segment, 0
		}
		d, err := t.drainSegment(onLine)
		delivered = delivered || d
		if err != nil {
			return delivered, err
		}
	}
	return delivered, nil
}

func (t *segmentTail) drainSegment(onLine func(string) error) (delivered bool, err error) {
	if t.f == nil {
		f, err := os.Open(filepath.Join(t.dir, t.segment+".log"))
		if os.IsNotExist(err) {
			return false, nil // deleted by retention
		}
		if err != nil {
			return false, err
		}
		if _, err := f.Seek(t.offset, io.SeekStart); err != nil {
			f.Close()
			return false, err
		}
		t.f, t.br = f, bufio.NewReader(f)
	}
	for {
		chunk, err := t.br.ReadString('\n')
		t.partial.WriteString(chunk)
		if err == io.EOF {
			return delivered, nil // keep any partial line until its newline arrives
		}
		if err != nil {
			return delivered, err
		}
		line := t.partial.String()
		t.partial.Reset()
		if err := onLine(strings.TrimRight(line, "\r\n")); err != nil {
			return delivered, err
		}
		t.offset += int64(len(line))
		delivered = true
	}
}

func (t *segmentTail) close() {
	if t.f != nil {
		t.f.Close()
		t.f, t.br = nil, nil
	}
	t.partial.Reset()
}

// podTail follows every container of a pod. Lines from different containers
// are delivered as they're read, so they're interleaved in near-real time
// rather than strictly by timestamp.
type podTail struct {
	logsRoot, namespace, pod string
	containers               map[string]*segmentTail
}

func newPodTail(logsRoot, namespace, pod string) *podTail {
	return &podTail{logsRoot: logsRoot, namespace: namespace, pod: pod, containers: map[string]*segmentTail{}}
}

// skipHistory moves past everything stored so far. Without it, a tail starts
// from the pod's first line.
func (t *podTail) skipHistory() error {
	containers, err := storage.ListContainers(t.logsRoot, t.namespace, t.pod)
	if err != nil {
		return err
	}
	for _, container := range containers {
		segments, err := storage.ListSegments(t.logsRoot, t.namespace, t.pod, container)
		if err != nil {
			return err
		}
		ct := t.container(container)
		if len(segments) == 0 {
			continue
		}
		latest := segments[len(segments)-1]
		info, err := os.Stat(filepath.Join(ct.dir, latest+".log"))
		if os.IsNotExist(err) {
			continue // deleted by retention
		}
		if err != nil {
			return err
		}
		ct.segment, ct.offset = latest, info.Size()
	}
	return nil
}

func (t *podTail) container(name string) *segmentTail {
	ct, ok := t.containers[name]
	if !ok {
		ct = &segmentTail{dir: storage.ContainerDir(t.logsRoot, t.namespace, t.pod, name)}
		t.containers[name] = ct
	}
	return ct
}

// drain delivers every complete line written since the last call, including
// those of containers that have started since.
func (t *podTail) drain(onLine func(string) error) (delivered bool, err error) {
	containers, err := storage.ListContainers(t.logsRoot, t.namespace, t.pod)
	if err != nil {
		return false, nil // the pod dir may be mid-cleanup; retry next time
	}
	for _, container := range containers {
		segments, err := storage.ListSegments(t.logsRoot, t.namespace, t.pod, container)
		if err != nil {
			continue
		}
		d, err := t.container(container).drain(segments, onLine)
		delivered = delivered || d
		if err != nil {
			return delivered, err
		}
	}
	return delivered, nil
}

// run delivers lines to onLine as they're written, until ctx is cancelled or
// onLine returns an error. If finished is non-nil, run also returns once it
// has reported true, with nothing written, for timing.idle. A later run
// carries on from the same place.
func (t *podTail) run(ctx context.Context, timing tailTiming, finished func() bool, onLine func(string) error) error {
	defer t.close()
	idleSince := time.Now()
	for {
		delivered, err := t.drain(onLine)
		if err != nil {
			return err
		}
		if delivered || finished == nil || !finished() {
			idleSince = time.Now()
		} else if time.Since(idleSince) >= timing.idle {
			return nil
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(timing.poll):
		}
	}
}

func (t *podTail) close() {
	for _, ct := range t.containers {
		ct.close()
	}
}

// StreamWorkloadLogs tails every pod in the workload onto a single stream,
// picking up pods that start while it runs, such as during a rollout.
//
// Leaving both Kind and Name empty requests a namespace-wide live tail of
// every pod in the namespace, rather than one workload's pods.
func (s *LogService) StreamWorkloadLogs(ctx context.Context, r *connect.Request[pb.StreamWorkloadLogsRequest], stream *connect.ServerStream[pb.StreamWorkloadLogsResponse]) error {
	req := r.Msg
	namespaceWide := req.Kind == "" && req.Name == ""
	if req.Namespace == "" || (!namespaceWide && (req.Kind == "" || req.Name == "")) {
		return connect.NewError(connect.CodeInvalidArgument, errors.New("namespace is required, and kind and name must both be set or both be empty"))
	}

	// The tailers must have stopped before the stream is given back.
	var wg sync.WaitGroup
	defer wg.Wait()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	tail := &workloadTail{
		svc: s, namespace: req.Namespace, kind: req.Kind, name: req.Name,
		pods: map[string]*workloadPod{}, others: map[string]bool{},
	}
	// Pods stored already are followed from here on. Any that turn up later
	// are read from their first line.
	if err := tail.discover(true); err != nil {
		return connect.NewError(connect.CodeInternal, fmt.Errorf("list pods: %v", err))
	}
	if len(tail.pods) == 0 {
		if namespaceWide {
			return connect.NewError(connect.CodeNotFound, fmt.Errorf("no logs found in namespace %s", req.Namespace))
		}
		return connect.NewError(connect.CodeNotFound, fmt.Errorf("no logs found for %s %s/%s", req.Kind, req.Namespace, req.Name))
	}
	// Send the headers now, so the client knows the tail is running even if
	// the workload logs nothing.
	if err := stream.Send(nil); err != nil {
		return err
	}

	lines := make(chan string, 64)
	stopped := make(chan string)
	onLine := func(line string) error {
		select {
		case lines <- line:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	startActive := func() {
		for name, pod := range tail.pods {
			if pod.running || !s.active.IsActive(req.Namespace, name) {
				continue
			}
			pod.running = true
			wg.Add(1)
			go func() {
				defer wg.Done()
				finished := func() bool { return !s.active.IsActive(req.Namespace, name) }
				_ = pod.tail.run(ctx, s.tailTiming, finished, onLine) // picked up again if still active
				select {
				case stopped <- name:
				case <-ctx.Done():
				}
			}()
		}
	}
	startActive()

	discovery := time.NewTicker(s.tailTiming.discovery)
	defer discovery.Stop()
	for {
		select {
		case line := <-lines:
			if err := stream.Send(&pb.StreamWorkloadLogsResponse{Line: line}); err != nil {
				return err
			}
		case name := <-stopped:
			tail.pods[name].running = false
		case <-discovery.C:
			// A failure to list is retried at the next tick.
			_ = tail.discover(false)
			startActive()
		case <-ctx.Done():
			return nil
		}
	}
}

// workloadTail tracks which stored pods belong to the workload being tailed.
type workloadTail struct {
	svc                   *LogService
	namespace, kind, name string // kind and name are empty for the whole namespace

	pods map[string]*workloadPod
	// others holds the pods that aren't in pods: true if they belong to
	// something else, false while their owner isn't recorded. Remembering
	// them means each pod's metadata is normally read only once.
	others map[string]bool
}

type workloadPod struct {
	tail    *podTail
	running bool
}

// discover updates pods to match what is stored. When initial is set, or if a
// pod was already stored at the initial call, the pod's history is skipped.
func (t *workloadTail) discover(initial bool) error {
	names, err := storage.ListPodDirs(t.svc.logsRoot, t.namespace)
	if err != nil {
		return err
	}
	stored := make(map[string]bool, len(names))
	for _, name := range names {
		stored[name] = true
		settled, waiting := t.others[name]
		if t.pods[name] != nil || settled {
			continue
		}
		ours, known := t.owns(name)
		if !ours {
			// A pod new since the initial call isn't noted until its owner
			// is known, so that its first lines aren't taken for history.
			if known || initial {
				t.others[name] = known
			}
			continue
		}
		tail := newPodTail(t.svc.logsRoot, t.namespace, name)
		if initial || waiting {
			if err := tail.skipHistory(); err != nil {
				if initial {
					return err
				}
				continue
			}
		}
		t.pods[name] = &workloadPod{tail: tail}
		delete(t.others, name)
	}
	// Forget pods whose logs have all been deleted.
	for name, pod := range t.pods {
		if !stored[name] && !pod.running {
			delete(t.pods, name)
		}
	}
	for name := range t.others {
		if !stored[name] {
			delete(t.others, name)
		}
	}
	return nil
}

// owns reports whether a pod belongs to the workload. known is false if that
// can't be told yet, as its owner hasn't been recorded.
func (t *workloadTail) owns(pod string) (ours, known bool) {
	switch t.kind {
	case "":
		return true, true
	case "Pod":
		return pod == t.name, true
	}
	meta, err := storage.ReadPodMeta(t.svc.logsRoot, t.namespace, pod)
	if err != nil {
		return false, false
	}
	return ownedBy(meta, t.kind, t.name), meta.OwnerKind != ""
}
