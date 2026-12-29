package portd

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/caddyserver/caddy/v2"
	_ "github.com/caddyserver/caddy/v2/modules/caddyhttp/reverseproxy"
	_ "github.com/caddyserver/caddy/v2/modules/caddyhttp/rewrite"
)

// TestMain points portd at a free port before any test runs, so that no test can
// reach a Caddy that is really in use on this machine.
func TestMain(m *testing.M) {
	adminBase = fmt.Sprintf("http://127.0.0.1:%d", freePort())
	os.Exit(m.Run())
}

func freePort() int {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		panic(err)
	}
	defer listener.Close()
	return listener.Addr().(*net.TCPAddr).Port
}

// startCaddy runs a real Caddy with portd inside the test process and returns the
// address of its HTTP server.
func startCaddy(t *testing.T, persistFile string, interval time.Duration) string {
	t.Helper()
	adminPort, httpPort := freePort(), freePort()
	adminBase = fmt.Sprintf("http://127.0.0.1:%d", adminPort)
	restoreOnce = sync.Once{}
	registriesMu.Lock()
	registries = map[string]*Registry{}
	registriesMu.Unlock()

	config := fmt.Sprintf(`{
		"admin": {"listen": "127.0.0.1:%d", "config": {"persist": false}},
		"logging": {"logs": {"default": {"level": "ERROR"}}},
		"apps": {
			"http": {"servers": {"srv0": {"listen": ["127.0.0.1:%d"], "automatic_https": {"disable": true}}}},
			"portd": {"persist_file": %q, "health_interval": %d, "port_range_start": 42000, "port_range_end": 42099}
		}
	}`, adminPort, httpPort, persistFile, interval.Nanoseconds())
	if err := caddy.Load([]byte(config), true); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { caddy.Stop() })

	eventually(t, "landing page route", func() bool { return hasRoute(t, "landing") })
	return fmt.Sprintf("http://127.0.0.1:%d", httpPort)
}

func eventually(t *testing.T, what string, check func() bool) {
	t.Helper()
	deadline := time.Now().Add(4 * time.Second)
	for !check() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for: %s", what)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func hasRoute(t *testing.T, name string) bool {
	t.Helper()
	status, _, err := adminRequest(http.MethodGet, "/id/portd_"+name, nil)
	return err == nil && status == http.StatusOK
}

func call(method, path string, body interface{}) (int, map[string]interface{}, error) {
	data, err := json.Marshal(body)
	if err != nil {
		return 0, nil, err
	}
	req, err := http.NewRequest(method, adminBase+path, bytes.NewReader(data))
	if err != nil {
		return 0, nil, err
	}
	client := &http.Client{Timeout: 20 * time.Second, Transport: &http.Transport{DisableKeepAlives: true}}
	resp, err := client.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	var reply map[string]interface{}
	json.NewDecoder(resp.Body).Decode(&reply)
	return resp.StatusCode, reply, nil
}

func mustCall(t *testing.T, method, path string, body interface{}) map[string]interface{} {
	t.Helper()
	status, reply, err := call(method, path, body)
	if err != nil || status != http.StatusOK {
		t.Fatalf("%s %s %v: status %d, reply %v, error %v", method, path, body, status, reply, err)
	}
	return reply
}

func TestSimultaneousAllocateAndDeregister(t *testing.T) {
	persistFile := filepath.Join(t.TempDir(), "registry.json")
	startCaddy(t, persistFile, time.Hour)
	mustCall(t, http.MethodPost, "/portd/register", map[string]interface{}{"name": "keeper", "port": 41999})

	names := []string{"a", "a-api", "b", "b-api", "c", "c-api"}
	together := func(method, path string) {
		var wg sync.WaitGroup
		for _, name := range names {
			wg.Add(1)
			go func(name string) {
				defer wg.Done()
				status, reply, err := call(method, path, map[string]string{"name": name})
				if err != nil || status != http.StatusOK {
					t.Errorf("%s %s: status %d, reply %v, error %v", path, name, status, reply, err)
				}
			}(name)
		}
		wg.Wait()
	}

	for round := 0; round < 10; round++ {
		together(http.MethodPost, "/portd/allocate")
		ports := map[int]string{}
		for _, name := range names {
			svc := activeApp.registry.Get(name)
			if svc == nil {
				t.Fatalf("round %d: %s is not registered", round, name)
			}
			if other, taken := ports[svc.Port]; taken {
				t.Fatalf("round %d: %s and %s both have port %d", round, name, other, svc.Port)
			}
			ports[svc.Port] = name
			if !hasRoute(t, name) {
				t.Fatalf("round %d: %s has no route", round, name)
			}
		}

		together(http.MethodDelete, "/portd/deregister")
		for _, name := range names {
			if activeApp.registry.Get(name) != nil || hasRoute(t, name) {
				t.Fatalf("round %d: %s is still there", round, name)
			}
		}
		saved := NewRegistry(persistFile, testLogger())
		if err := saved.Load(); err != nil {
			t.Fatalf("round %d: %v", round, err)
		}
		if len(saved.List()) != 1 || saved.Get("keeper") == nil || !hasRoute(t, "keeper") {
			t.Fatalf("round %d: the service nobody touched was lost", round)
		}
	}
}

func TestRegisteringAgainRestoresMissingRoute(t *testing.T) {
	startCaddy(t, filepath.Join(t.TempDir(), "registry.json"), time.Hour)
	register := map[string]interface{}{"name": "svc", "port": 41998}

	for _, path := range []string{"/portd/register", "/portd/allocate"} {
		mustCall(t, http.MethodPost, "/portd/register", register)
		if err := RemoveRoute("svc"); err != nil || hasRoute(t, "svc") {
			t.Fatalf("could not remove the route: %v", err)
		}
		reply := mustCall(t, http.MethodPost, path, register)
		if !hasRoute(t, "svc") {
			t.Errorf("%s did not restore the route", path)
		}
		if path == "/portd/allocate" && reply["port"] != float64(41998) {
			t.Errorf("allocate changed the port: %v", reply)
		}
	}
}

func TestRegisteringAgainAppliesNewSettings(t *testing.T) {
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, r.URL.Path)
	}))
	defer backend.Close()
	base := startCaddy(t, filepath.Join(t.TempDir(), "registry.json"), time.Hour)
	port := backend.Listener.Addr().(*net.TCPAddr).Port

	for _, want := range []struct {
		strip bool
		path  string
	}{{true, "/x"}, {false, "/svc/x"}} {
		mustCall(t, http.MethodPost, "/portd/register",
			map[string]interface{}{"name": "svc", "port": port, "strip_prefix": want.strip})
		resp, err := http.Get(base + "/svc/x")
		if err != nil {
			t.Fatal(err)
		}
		got, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if string(got) != want.path {
			t.Errorf("strip_prefix %v: backend saw %q, expected %q", want.strip, got, want.path)
		}
	}
}

func TestRouteReturnsWhenServiceRecovers(t *testing.T) {
	var down atomic.Bool
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if down.Load() {
			w.WriteHeader(http.StatusInternalServerError)
		}
	}))
	defer backend.Close()
	startCaddy(t, filepath.Join(t.TempDir(), "registry.json"), 50*time.Millisecond)
	mustCall(t, http.MethodPost, "/portd/register", map[string]interface{}{
		"name": "svc", "port": backend.Listener.Addr().(*net.TCPAddr).Port, "health_uri": "/",
	})

	for round := 0; round < 3; round++ {
		down.Store(true)
		eventually(t, "route removed and service unhealthy", func() bool {
			return !hasRoute(t, "svc") && !activeApp.registry.Get("svc").Healthy
		})
		down.Store(false)
		eventually(t, "route restored and service healthy", func() bool {
			return hasRoute(t, "svc") && activeApp.registry.Get("svc").Healthy
		})
	}
}

func TestUnreadableRegistryFileIsKept(t *testing.T) {
	persistFile := filepath.Join(t.TempDir(), "registry.json")
	broken := []byte(`{"svc": {"port": 1}}"trailing`)
	if err := os.WriteFile(persistFile, broken, 0644); err != nil {
		t.Fatal(err)
	}
	startCaddy(t, persistFile, time.Hour)
	mustCall(t, http.MethodPost, "/portd/register", map[string]interface{}{"name": "svc", "port": 41997})

	kept, _ := filepath.Glob(persistFile + ".unreadable-*")
	if len(kept) != 1 {
		t.Fatalf("expected the unreadable file to be kept, found %v", kept)
	}
	if data, _ := os.ReadFile(kept[0]); !bytes.Equal(data, broken) {
		t.Errorf("kept file changed: %s", data)
	}
}

func TestRoutesReturnAfterRestart(t *testing.T) {
	persistFile := filepath.Join(t.TempDir(), "registry.json")
	startCaddy(t, persistFile, time.Hour)
	mustCall(t, http.MethodPost, "/portd/register", map[string]interface{}{"name": "svc", "port": 41996})
	if err := caddy.Stop(); err != nil {
		t.Fatal(err)
	}
	startCaddy(t, persistFile, time.Hour)
	if !hasRoute(t, "svc") {
		t.Error("route was not restored from the registry file")
	}
}
