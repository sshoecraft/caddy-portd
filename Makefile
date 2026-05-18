# portd — Caddy plugin Makefile
#
# Usage:
#   make                            Build ./caddy with portd plugin baked in
#   make install                    Install (defaults: user → ~/.portd, root → /usr/local)
#   make uninstall                  Remove binary + systemd unit (config preserved)
#   make clean                      Remove built binary
#   make help                       Show variables and targets
#
# Defaults branch on `id -u`:
#   non-root:  PREFIX=$(HOME)/.portd, MODE=user, ports 8080/8443,
#              systemd unit at ~/.config/systemd/user/portd.service
#   root:      PREFIX=/usr/local,     MODE=system, ports 80/443,
#              systemd unit at /etc/systemd/system/portd.service
#
# Override anything: `PREFIX=/opt/portd MODE=system make install`.

# ---------------------------------------------------------------------------
# Mode + path detection
# ---------------------------------------------------------------------------

EUID := $(shell id -u)

ifeq ($(EUID),0)
  PREFIX ?= /usr/local
  MODE   ?= system
else
  PREFIX ?= $(HOME)/.portd
  MODE   ?= user
endif

ifeq ($(MODE),user)
  HTTP_PORT   ?= 8080
  HTTPS_PORT  ?= 8443
  SYSTEMD_DIR := $(HOME)/.config/systemd/user
  SYSTEMCTL   := systemctl --user
  UNIT_TARGET := default.target
else
  HTTP_PORT   ?= 80
  HTTPS_PORT  ?= 443
  SYSTEMD_DIR := /etc/systemd/system
  SYSTEMCTL   := systemctl
  UNIT_TARGET := multi-user.target
endif

UNIT_FILE   := $(SYSTEMD_DIR)/portd.service
CADDYFILE   := $(PREFIX)/etc/Caddyfile
REGISTRY    := $(PREFIX)/etc/portd-registry.json
BINARY      := $(PREFIX)/bin/caddy

GO_SRCS     := $(wildcard *.go)

.PHONY: all build install uninstall clean help

all: build
build: caddy

# ---------------------------------------------------------------------------
# Build (xcaddy)
# ---------------------------------------------------------------------------

caddy: $(GO_SRCS) go.mod go.sum xcaddy
	@echo ">> ./xcaddy build --with github.com/sshoecraft/caddy-portd=$(CURDIR)"
	@./xcaddy build --with github.com/sshoecraft/caddy-portd=$(CURDIR)
	@echo
	@./caddy version | head -1

xcaddy:
	@echo ">> building xcaddy into $(CURDIR)"
	@GOBIN=$(CURDIR) go install github.com/caddyserver/xcaddy/cmd/xcaddy@latest

# ---------------------------------------------------------------------------
# Install
# ---------------------------------------------------------------------------

# Caddyfile body (default — preserved on reinstall if user has edited it).
define CADDYFILE_BODY
# Caddyfile written by portd Makefile ($(MODE) mode).
# Edit freely; reinstalling will not overwrite this file.

{
    admin localhost:2019

    portd {
        persist_file $(REGISTRY)
        health_interval 30s
        port_range 8200-8299
    }
}

:$(HTTP_PORT) {
    # portd dynamically adds reverse-proxy routes for registered services.
}
endef
export CADDYFILE_BODY

# systemd unit body (regenerated on every install — paths may have changed).
ifeq ($(MODE),user)
define UNIT_BODY
[Unit]
Description=Caddy with portd (user)
After=network.target

[Service]
Type=notify
ExecStart=$(BINARY) run --config $(CADDYFILE)
ExecReload=$(BINARY) reload --config $(CADDYFILE) --force
Restart=on-failure

[Install]
WantedBy=$(UNIT_TARGET)
endef
else
define UNIT_BODY
[Unit]
Description=Caddy with portd
After=network-online.target
Wants=network-online.target

[Service]
Type=notify
ExecStart=$(BINARY) run --config $(CADDYFILE)
ExecReload=$(BINARY) reload --config $(CADDYFILE) --force
Restart=on-failure
AmbientCapabilities=CAP_NET_BIND_SERVICE

[Install]
WantedBy=$(UNIT_TARGET)
endef
endif
export UNIT_BODY

install: caddy
	@echo ">> Installing portd ($(MODE) mode)"
	@echo "   PREFIX     = $(PREFIX)"
	@echo "   HTTP port  = $(HTTP_PORT)"
	@echo "   unit file  = $(UNIT_FILE)"
	@echo
	install -d "$(PREFIX)/bin" "$(PREFIX)/etc" "$(PREFIX)/logs"
	install -m 755 caddy "$(BINARY)"
ifeq ($(MODE),system)
	@if command -v setcap >/dev/null 2>&1; then \
	    setcap cap_net_bind_service=+ep "$(BINARY)" && \
	    echo ">> setcap cap_net_bind_service on $(BINARY)"; \
	else \
	    echo "!! setcap not found — caddy may not be able to bind :$(HTTP_PORT)"; \
	fi
endif
	@if [ -f "$(CADDYFILE)" ]; then \
	    echo ">> $(CADDYFILE) exists — preserved"; \
	else \
	    echo "$$CADDYFILE_BODY" > "$(CADDYFILE)"; \
	    echo ">> wrote $(CADDYFILE)"; \
	fi
	install -d "$(SYSTEMD_DIR)"
	@echo "$$UNIT_BODY" > "$(UNIT_FILE)"
	@echo ">> wrote $(UNIT_FILE)"
	@$(SYSTEMCTL) daemon-reload
	@echo
	@echo "Install complete. Next:"
	@echo "  $(SYSTEMCTL) enable --now portd"
	@echo "  $(SYSTEMCTL) status portd"
	@echo "  journalctl $(if $(filter user,$(MODE)),--user )-u portd -f"
	@echo
	@echo "Once running:"
	@echo "  http://localhost:$(HTTP_PORT)/                     (landing page)"
	@echo "  http://localhost:2019/portd/services               (registered services)"

# ---------------------------------------------------------------------------
# Uninstall
# ---------------------------------------------------------------------------

uninstall:
	@echo ">> Uninstalling portd ($(MODE) mode) from $(PREFIX)"
	-@$(SYSTEMCTL) disable --now portd 2>/dev/null || true
	-@rm -f "$(UNIT_FILE)"
	-@$(SYSTEMCTL) daemon-reload 2>/dev/null || true
	-@rm -f "$(BINARY)"
	@echo
	@echo "Removed: $(BINARY), $(UNIT_FILE)"
	@echo "Preserved (delete manually if you want them gone):"
	@echo "  $(CADDYFILE)"
	@echo "  $(REGISTRY)"
	@echo "  $(PREFIX)/logs/"

# ---------------------------------------------------------------------------
# Misc
# ---------------------------------------------------------------------------

clean:
	rm -f caddy xcaddy

help:
	@echo "portd Makefile"
	@echo
	@echo "Targets:"
	@echo "  make             Build ./caddy with portd"
	@echo "  make install     Install (current: PREFIX=$(PREFIX), MODE=$(MODE))"
	@echo "  make uninstall   Remove binary + unit (config preserved)"
	@echo "  make clean       Remove ./caddy"
	@echo
	@echo "Detected:"
	@echo "  EUID         = $(EUID)"
	@echo "  PREFIX       = $(PREFIX)"
	@echo "  MODE         = $(MODE)"
	@echo "  HTTP_PORT    = $(HTTP_PORT)"
	@echo "  SYSTEMD_DIR  = $(SYSTEMD_DIR)"
	@echo
	@echo "Examples:"
	@echo "  make && make install                       # user install to ~/.portd"
	@echo "  make && sudo make install                  # system install to /usr/local"
	@echo "  PREFIX=/opt/portd sudo make install        # system, custom prefix"
