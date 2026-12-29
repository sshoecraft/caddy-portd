package portd

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"reflect"
	"strconv"
	"time"

	"github.com/caddyserver/caddy/v2"
)

// adminBase is where portd reaches Caddy's admin API.
var adminBase = defaultAdminBase()

// defaultAdminBase follows Caddy's own default, localhost:2019 unless the
// CADDY_ADMIN environment variable says otherwise.
func defaultAdminBase() string {
	addr, err := caddy.ParseNetworkAddress(caddy.DefaultAdminListen)
	if err != nil || addr.IsUnixNetwork() || addr.StartPort == 0 {
		return "http://localhost:2019"
	}
	host := addr.Host
	if ip := net.ParseIP(host); host == "" || (ip != nil && ip.IsUnspecified()) {
		host = "localhost"
	}
	return "http://" + net.JoinHostPort(host, strconv.Itoa(int(addr.StartPort)))
}

// Each request uses a new connection. Every config change replaces the admin
// server, and a POST sent on a connection kept from the old one can be lost.
var httpClient = &http.Client{
	Timeout:   5 * time.Second,
	Transport: &http.Transport{DisableKeepAlives: true},
}

// adminRequest returns the status and body of a request to Caddy's admin API.
func adminRequest(method, path string, body []byte) (int, []byte, error) {
	req, err := http.NewRequest(method, adminBase+path, bytes.NewReader(body))
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", adminBase)

	resp, err := httpClient.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	return resp.StatusCode, data, err
}

// FindHTTPServer returns the name of the first configured HTTP server.
func FindHTTPServer() (string, error) {
	status, data, err := adminRequest(http.MethodGet, "/config/apps/http/servers", nil)
	if err != nil {
		return "", fmt.Errorf("failed to query servers: %w", err)
	}
	if status != http.StatusOK {
		return "", fmt.Errorf("unexpected status %d", status)
	}

	var servers map[string]json.RawMessage
	if err := json.Unmarshal(data, &servers); err != nil {
		return "", fmt.Errorf("failed to decode servers: %w", err)
	}

	for name := range servers {
		return name, nil
	}
	return "", fmt.Errorf("no HTTP servers configured")
}

// EnsureRoute makes Caddy's live route for a service match its entry. It changes
// nothing, and so causes no config reload, when the route is already right.
func EnsureRoute(svc *ServiceEntry) error {
	return ensureRoute("portd_"+svc.Name, buildRouteJSON(svc))
}

// EnsureLandingRoute makes sure the portd landing page is served at /.
func EnsureLandingRoute() error {
	return ensureRoute("portd_landing", buildLandingRouteJSON())
}

func ensureRoute(id string, route map[string]interface{}) error {
	routeBytes, err := json.Marshal(route)
	if err != nil {
		return fmt.Errorf("failed to marshal route: %w", err)
	}

	status, data, err := adminRequest(http.MethodGet, "/id/"+id, nil)
	if err != nil {
		return fmt.Errorf("failed to query route: %w", err)
	}

	var method, path string
	switch status {
	case http.StatusOK:
		var current, wanted interface{}
		if json.Unmarshal(data, &current) == nil && json.Unmarshal(routeBytes, &wanted) == nil &&
			reflect.DeepEqual(current, wanted) {
			return nil
		}
		method, path = http.MethodPatch, "/id/"+id
	case http.StatusNotFound:
		server, err := FindHTTPServer()
		if err != nil {
			return err
		}
		// Wrap as array so Caddy can unmarshal into RouteList whether routes is
		// nil or already populated. POSTing a single object fails when routes
		// hasn't been initialized.
		routeBytes = append(append([]byte{'['}, routeBytes...), ']')
		method, path = http.MethodPost, fmt.Sprintf("/config/apps/http/servers/%s/routes/...", server)
	default:
		return fmt.Errorf("failed to query route (status %d): %s", status, data)
	}

	status, data, err = adminRequest(method, path, routeBytes)
	if err != nil {
		return fmt.Errorf("failed to set route: %w", err)
	}
	if status != http.StatusOK {
		return fmt.Errorf("failed to set route (status %d): %s", status, data)
	}
	return nil
}

// RemoveRoute removes a service's route from Caddy by its @id. A route that is
// already gone is not an error.
func RemoveRoute(name string) error {
	status, data, err := adminRequest(http.MethodDelete, "/id/portd_"+name, nil)
	if err != nil {
		return fmt.Errorf("failed to remove route: %w", err)
	}
	if status != http.StatusOK && status != http.StatusNotFound {
		return fmt.Errorf("failed to remove route (status %d): %s", status, data)
	}
	return nil
}

func buildRouteJSON(svc *ServiceEntry) map[string]interface{} {
	dial := fmt.Sprintf("%s:%d", svc.Host, svc.Port)

	handlers := []interface{}{}

	if svc.StripPrefix {
		handlers = append(handlers, map[string]interface{}{
			"handler":           "rewrite",
			"strip_path_prefix": "/" + svc.Name,
		})
	}

	handlers = append(handlers, map[string]interface{}{
		"handler":   "reverse_proxy",
		"upstreams": []map[string]string{{"dial": dial}},
	})

	return map[string]interface{}{
		"@id": "portd_" + svc.Name,
		"match": []map[string]interface{}{
			{"path": []string{"/" + svc.Name, "/" + svc.Name + "/*"}},
		},
		"handle":   handlers,
		"terminal": true,
	}
}

func buildLandingRouteJSON() map[string]interface{} {
	return map[string]interface{}{
		"@id": "portd_landing",
		"match": []map[string]interface{}{
			{"path": []string{"/"}},
		},
		"handle": []map[string]interface{}{
			{"handler": "portd_landing"},
		},
		"terminal": true,
	}
}
