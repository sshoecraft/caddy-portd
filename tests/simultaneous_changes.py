#!/usr/bin/env python3
"""Start and stop several services at the same moment against a built caddy binary.

Usage: python3 tests/simultaneous_changes.py PATH_TO_CADDY [ROUNDS]

Runs the binary in a temporary home on free ports. It uses CADDY_ADMIN to keep
portd's own admin requests on that instance, so the binary must be one that
honours it: an older portd always calls localhost:2019 and is refused here.
"""
import json
import os
import socket
import subprocess
import sys
import tempfile
import threading
import time
import urllib.error
import urllib.request
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

NAMES = ["alpha", "alpha-api", "beta", "beta-api", "gamma", "gamma-api", "delta", "delta-api"]


def free_port():
    with socket.socket() as sock:
        sock.bind(("127.0.0.1", 0))
        return sock.getsockname()[1]


def request(method, url, body=None):
    data = None if body is None else json.dumps(body).encode()
    req = urllib.request.Request(url, data=data, method=method, headers={"Content-Type": "application/json"})
    try:
        with urllib.request.urlopen(req, timeout=20) as resp:
            return resp.status, resp.read()
    except urllib.error.HTTPError as err:
        return err.code, err.read()


def together(work):
    results, barrier = {}, threading.Barrier(len(NAMES))

    def run(name):
        barrier.wait()
        started = time.time()
        try:
            status, body = work(name)
        except OSError as err:
            status, body = 0, str(err).encode()
        results[name] = (status, body, time.time() - started)

    threads = [threading.Thread(target=run, args=(name,)) for name in NAMES]
    for thread in threads:
        thread.start()
    for thread in threads:
        thread.join()
    return results


class Echo(BaseHTTPRequestHandler):
    def do_GET(self):
        body = str(self.server.server_port).encode()
        self.send_response(200)
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)

    def log_message(self, *args):
        pass


def main():
    binary = os.path.abspath(sys.argv[1])
    rounds = int(sys.argv[2]) if len(sys.argv) > 2 else 20
    with open(binary, "rb") as handle:
        # Text only in versions of portd that follow CADDY_ADMIN. An older one
        # would change the routes of whatever Caddy is on localhost:2019.
        if b".unreadable-" not in handle.read():
            sys.exit("this binary's portd is too old to test safely")

    admin_port, http_port, range_start = free_port(), free_port(), 40000 + os.getpid() % 90 * 100
    admin, web = "http://localhost:%d" % admin_port, "http://127.0.0.1:%d" % http_port
    failures, slowest = [], 0.0

    with tempfile.TemporaryDirectory() as home:
        registry = os.path.join(home, "registry.json")
        caddyfile = os.path.join(home, "Caddyfile")
        with open(caddyfile, "w") as handle:
            handle.write("{\n admin localhost:%d\n persist_config off\n portd {\n  persist_file %s\n"
                         "  health_interval 1s\n  port_range %d-%d\n }\n}\n:%d {\n bind 127.0.0.1\n}\n"
                         % (admin_port, registry, range_start, range_start + 99, http_port))
        env = dict(os.environ, HOME=home, XDG_CONFIG_HOME=home, XDG_DATA_HOME=home,
                   CADDY_ADMIN="localhost:%d" % admin_port)
        log = open(os.path.join(home, "caddy.log"), "wb")
        proc = subprocess.Popen([binary, "run", "--config", caddyfile], env=env, stdout=log, stderr=log)
        keeper = ThreadingHTTPServer(("127.0.0.1", 0), Echo)
        threading.Thread(target=keeper.serve_forever, daemon=True).start()
        try:
            for attempt in range(100):
                try:
                    if request("GET", admin + "/id/portd_landing")[0] == 200:
                        break
                except OSError:
                    pass
                time.sleep(0.1)
            else:
                sys.exit("caddy did not start: " + open(log.name).read()[-2000:])
            request("POST", admin + "/portd/register",
                    {"name": "keeper", "port": keeper.server_port, "health_uri": "/"})

            for number in range(rounds):
                servers = []
                started = together(lambda n: request("POST", admin + "/portd/allocate",
                                                     {"name": n, "health_uri": "/"}))
                slowest = max([slowest] + [r[2] for r in started.values()])
                bad = {n: r[:2] for n, r in started.items() if r[0] != 200}
                if bad:
                    failures.append("round %d allocate: %s" % (number, bad))
                    break
                ports = {n: json.loads(r[1])["port"] for n, r in started.items()}
                if len(set(ports.values())) != len(NAMES):
                    failures.append("round %d: shared ports %s" % (number, ports))
                    break
                for port in ports.values():
                    server = ThreadingHTTPServer(("127.0.0.1", port), Echo)
                    threading.Thread(target=server.serve_forever, daemon=True).start()
                    servers.append(server)
                for name, port in dict(ports, keeper=keeper.server_port).items():
                    status, body = request("GET", "%s/%s/" % (web, name))
                    if (status, body) != (200, str(port).encode()):
                        failures.append("round %d: /%s/ gave %s %r, expected port %d"
                                        % (number, name, status, body, port))
                stopped = together(lambda n: request("DELETE", admin + "/portd/deregister", {"name": n}))
                slowest = max([slowest] + [r[2] for r in stopped.values()])
                bad = {n: r[:2] for n, r in stopped.items() if r[0] != 200}
                if bad:
                    failures.append("round %d deregister: %s" % (number, bad))
                for server in servers:
                    server.shutdown()
                    server.server_close()
                with open(registry) as handle:
                    left = sorted(json.load(handle))
                if left != ["keeper"]:
                    failures.append("round %d: registry file has %s" % (number, left))
                if failures:
                    break
        finally:
            proc.terminate()
            proc.wait(timeout=20)
            log.close()
        with open(log.name) as handle:
            problems = [line.strip()[:300] for line in handle
                        if '"logger":"portd"' in line and ('"level":"error"' in line or '"level":"warn"' in line)]

    print("rounds %d, %d services at once, slowest call %.3fs" % (rounds, len(NAMES), slowest))
    for line in failures + problems[:10]:
        print("FAIL", line)
    sys.exit(1 if failures or problems else 0)


if __name__ == "__main__":
    main()
