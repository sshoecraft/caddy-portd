# portd — Caddy plugin Makefile
#
# Usage:
#   make                            Build ./caddy with portd plugin baked in
#   make install                    Install (defaults: user → ~/.portd, root → /usr/local)
#   make uninstall                  Remove binary + service unit (config preserved)
#   make clean                      Remove built binary
#   make help                       Show variables and targets
#
# Init system is detected from `uname -s`:
#   Linux   → systemd (.service unit in $SYSTEMD_DIR)
#   Darwin  → launchd (.plist in LaunchDaemons / LaunchAgents)
#
# Mode + paths branch on `id -u`:
#   non-root:  PREFIX=$(HOME)/.portd, MODE=user, ports 8080/8443
#   root:      PREFIX=/usr/local,     MODE=system, ports 80/443
#
# Override anything: `PREFIX=/opt/portd MODE=system make install`.

# ---------------------------------------------------------------------------
# Platform + mode + path detection
# ---------------------------------------------------------------------------

EUID    := $(shell id -u)
UNAME_S := $(shell uname -s)

ifeq ($(UNAME_S),Darwin)
  INIT_SYSTEM := launchd
else
  INIT_SYSTEM := systemd
endif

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
else
  HTTP_PORT   ?= 80
  HTTPS_PORT  ?= 443
endif

ifeq ($(INIT_SYSTEM),launchd)
  SERVICE_NAME := com.sshoecraft.portd
  ifeq ($(MODE),user)
    SERVICE_DIR := $(HOME)/Library/LaunchAgents
  else
    SERVICE_DIR := /Library/LaunchDaemons
  endif
  UNIT_FILE := $(SERVICE_DIR)/$(SERVICE_NAME).plist
else
  ifeq ($(MODE),user)
    SERVICE_DIR := $(HOME)/.config/systemd/user
    SYSTEMCTL   := systemctl --user
    UNIT_TARGET := default.target
  else
    SERVICE_DIR := /etc/systemd/system
    SYSTEMCTL   := systemctl
    UNIT_TARGET := multi-user.target
  endif
  UNIT_FILE := $(SERVICE_DIR)/portd.service
endif

CADDYFILE   := $(PREFIX)/etc/Caddyfile
REGISTRY    := $(PREFIX)/etc/portd-registry.json
BINARY      := $(PREFIX)/bin/caddy
LOG_DIR     := $(PREFIX)/logs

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
        port_range 5500-5599
    }
}

:$(HTTP_PORT) {
    # portd dynamically adds reverse-proxy routes for registered services.
}
endef
export CADDYFILE_BODY

# Service unit body (regenerated on every install — paths may have changed).
ifeq ($(INIT_SYSTEM),launchd)
define UNIT_BODY
<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
    <key>Label</key>
    <string>$(SERVICE_NAME)</string>
    <key>ProgramArguments</key>
    <array>
        <string>$(BINARY)</string>
        <string>run</string>
        <string>--config</string>
        <string>$(CADDYFILE)</string>
    </array>
    <key>RunAtLoad</key>
    <true/>
    <key>KeepAlive</key>
    <true/>
    <key>StandardOutPath</key>
    <string>$(LOG_DIR)/portd.log</string>
    <key>StandardErrorPath</key>
    <string>$(LOG_DIR)/portd.err</string>
</dict>
</plist>
endef
else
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
endif
export UNIT_BODY

install: caddy
	@echo ">> Installing portd ($(MODE) mode, $(INIT_SYSTEM))"
	@echo "   PREFIX     = $(PREFIX)"
	@echo "   HTTP port  = $(HTTP_PORT)"
	@echo "   unit file  = $(UNIT_FILE)"
	@echo
	install -d "$(PREFIX)/bin" "$(PREFIX)/etc" "$(LOG_DIR)"
	install -m 755 caddy "$(BINARY)"
ifeq ($(MODE),system)
ifeq ($(INIT_SYSTEM),systemd)
	@if command -v setcap >/dev/null 2>&1; then \
	    setcap cap_net_bind_service=+ep "$(BINARY)" && \
	    echo ">> setcap cap_net_bind_service on $(BINARY)"; \
	else \
	    echo "!! setcap not found — caddy may not be able to bind :$(HTTP_PORT)"; \
	fi
endif
endif
	@if [ -f "$(CADDYFILE)" ]; then \
	    echo ">> $(CADDYFILE) exists — preserved"; \
	else \
	    echo "$$CADDYFILE_BODY" > "$(CADDYFILE)"; \
	    echo ">> wrote $(CADDYFILE)"; \
	fi
	install -d "$(SERVICE_DIR)"
	@echo "$$UNIT_BODY" > "$(UNIT_FILE)"
	@echo ">> wrote $(UNIT_FILE)"
ifeq ($(INIT_SYSTEM),launchd)
	-@launchctl unload "$(UNIT_FILE)" 2>/dev/null || true
	@launchctl load -w "$(UNIT_FILE)"
	@echo ">> launchctl loaded $(SERVICE_NAME)"
else
	@$(SYSTEMCTL) daemon-reload
endif
	@echo
ifeq ($(INIT_SYSTEM),launchd)
	@echo "Install complete. Service loaded and starting."
	@echo "  launchctl list | grep $(SERVICE_NAME)"
	@echo "  tail -f $(LOG_DIR)/portd.log"
	@echo "  tail -f $(LOG_DIR)/portd.err"
else
	@echo "Install complete. Next:"
	@echo "  $(SYSTEMCTL) enable --now portd"
	@echo "  $(SYSTEMCTL) status portd"
	@echo "  journalctl $(if $(filter user,$(MODE)),--user )-u portd -f"
endif
	@echo
	@echo "Once running:"
	@echo "  http://localhost:$(HTTP_PORT)/                     (landing page)"
	@echo "  http://localhost:2019/portd/services               (registered services)"

# ---------------------------------------------------------------------------
# Uninstall
# ---------------------------------------------------------------------------

uninstall:
	@echo ">> Uninstalling portd ($(MODE) mode, $(INIT_SYSTEM)) from $(PREFIX)"
ifeq ($(INIT_SYSTEM),launchd)
	-@launchctl unload "$(UNIT_FILE)" 2>/dev/null || true
else
	-@$(SYSTEMCTL) disable --now portd 2>/dev/null || true
endif
	-@rm -f "$(UNIT_FILE)"
ifeq ($(INIT_SYSTEM),systemd)
	-@$(SYSTEMCTL) daemon-reload 2>/dev/null || true
endif
	-@rm -f "$(BINARY)"
	@echo
	@echo "Removed: $(BINARY), $(UNIT_FILE)"
	@echo "Preserved (delete manually if you want them gone):"
	@echo "  $(CADDYFILE)"
	@echo "  $(REGISTRY)"
	@echo "  $(LOG_DIR)/"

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
	@echo "  UNAME_S      = $(UNAME_S)"
	@echo "  INIT_SYSTEM  = $(INIT_SYSTEM)"
	@echo "  EUID         = $(EUID)"
	@echo "  PREFIX       = $(PREFIX)"
	@echo "  MODE         = $(MODE)"
	@echo "  HTTP_PORT    = $(HTTP_PORT)"
	@echo "  SERVICE_DIR  = $(SERVICE_DIR)"
	@echo "  UNIT_FILE    = $(UNIT_FILE)"
	@echo
	@echo "Examples:"
	@echo "  make && make install                       # user install to ~/.portd"
	@echo "  make && sudo make install                  # system install to /usr/local"
	@echo "  PREFIX=/opt/portd sudo make install        # system, custom prefix"
