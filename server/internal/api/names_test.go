package api

import (
	"encoding/binary"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"go.uber.org/zap"

	pb "github.com/lsparey/simple-logging/gen/simplelog/v1"
)

// post calls method with a JSON body over the Connect protocol and returns
// the raw response, framing the request as a stream needs.
func post(t *testing.T, base, method, body string, streaming bool) string {
	t.Helper()
	contentType := "application/json"
	if streaming {
		contentType = "application/connect+json"
		frame := make([]byte, 5, 5+len(body))
		binary.BigEndian.PutUint32(frame[1:], uint32(len(body)))
		body = string(append(frame, body...))
	}
	// A stream that is wrongly accepted would otherwise stay open for good.
	client := &http.Client{Timeout: 2 * time.Second}
	resp, err := client.Post(base+"/simplelog.v1.LogService/"+method, contentType, strings.NewReader(body))
	if err != nil {
		return err.Error()
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(resp.Body)
	return string(data)
}

// TestNamesAreValidatedEverywhere sends unsafe names to every RPC that takes
// one, found from the service definition so that new RPCs are included.
func TestNamesAreValidatedEverywhere(t *testing.T) {
	base := t.TempDir()
	root := filepath.Join(base, "logs")
	for _, dir := range []string{root, filepath.Join(root, ".indexes", "keys"), filepath.Join(base, "private", "secret-dir")} {
		if err := os.MkdirAll(dir, 0755); err != nil {
			t.Fatal(err)
		}
	}
	s := NewServer(ServerOptions{}, zap.NewNop())
	s.SetService(NewLogService(root, &fakeChecker{}, &fakeChecker{}))
	srv := httptest.NewServer(s.httpServer.Handler)
	defer srv.Close()

	unsafe := []string{"..", ".", "../private", "a/b", "/etc", ".indexes", "a\\b", "UPPER", "a b", "a\x00b"}
	checked := 0
	methods := pb.File_simplelog_v1_log_service_proto.Services().ByName("LogService").Methods()
	for i := range methods.Len() {
		method := methods.Get(i)
		fields := method.Input().Fields()
		for j := range fields.Len() {
			field := fields.Get(j)
			if _, ok := nameRules[string(field.Name())]; !ok {
				continue
			}
			for _, value := range unsafe {
				quoted, err := json.Marshal(value)
				if err != nil {
					t.Fatal(err)
				}
				body := `{"` + field.JSONName() + `":` + string(quoted) + `}`
				got := post(t, srv.URL, string(method.Name()), body, method.IsStreamingServer())
				if !strings.Contains(got, "invalid_argument") || !strings.Contains(got, "invalid "+string(field.Name())) {
					t.Errorf("%s %s=%q was not rejected: %.200q", method.Name(), field.Name(), value, got)
					break
				}
				checked++
			}
		}
	}
	if checked == 0 {
		t.Error("no RPC has a field covered by nameRules; were the fields renamed?")
	}

	for _, field := range []string{"ns", "pod", "container"} {
		for _, value := range unsafe {
			q := url.Values{"ns": {"default"}, "pod": {"web"}}
			q.Set(field, value)
			resp, err := http.Get(srv.URL + "/download?" + q.Encode())
			if err != nil {
				t.Fatal(err)
			}
			resp.Body.Close()
			if resp.StatusCode != http.StatusBadRequest {
				t.Errorf("/download %s=%q: status %d, want 400", field, value, resp.StatusCode)
			}
		}
	}
}

func TestNames_AcceptsKubernetesNames(t *testing.T) {
	for field, names := range map[string][]string{
		"namespace": {"default", "kube-system", "a1"},
		"pod":       {"web-7d9db94dd-tb29d", "kube-proxy-node.example.com", "0"},
		"container": {"app", "node-driver-registrar"},
	} {
		for _, name := range append(names, "") {
			if err := checkName(field, name); err != nil {
				t.Errorf("%s %q: %v", field, name, err)
			}
		}
	}
}
