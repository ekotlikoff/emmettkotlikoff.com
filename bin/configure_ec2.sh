#!/bin/bash
set -euo pipefail

# Configures a new amazonlinux2 instance to run the website

GO_VERSION="1.26.12"
GO_TARBALL="go${GO_VERSION}.linux-amd64.tar.gz"
GO_SHA256="625e6b3f7170876645a980a9c5813c1bba8b3182ba2d06f002b8dcbb599b9f1f"

id -u ekotlikoff >/dev/null 2>&1 || sudo useradd --create-home --shell /sbin/nologin ekotlikoff
getent group emmettkotlikoff_cert >/dev/null 2>&1 || sudo groupadd emmettkotlikoff_cert
sudo usermod -a -G emmettkotlikoff_cert ekotlikoff
sudo yum install -y git

# Install Go with SHA-256 verification https://go.dev/doc/install
TMP_GO_TAR="$(mktemp)"
trap 'rm -f "$TMP_GO_TAR"' EXIT
curl --proto '=https' --tlsv1.2 -fsSL "https://dl.google.com/go/${GO_TARBALL}" -o "$TMP_GO_TAR"
echo "${GO_SHA256}  ${TMP_GO_TAR}" | sha256sum -c -
sudo rm -rf /usr/local/go
sudo tar -C /usr/local -xzf "$TMP_GO_TAR"

# Install certbot via Amazon Linux Extras EPEL repository
sudo amazon-linux-extras install -y epel
sudo yum install -y certbot
sudo certbot --non-interactive --agree-tos -d emmettkotlikoff.com -m ekotlikoff@gmail.com certonly --standalone
sudo chgrp -R emmettkotlikoff_cert /etc/letsencrypt/archive /etc/letsencrypt/live
sudo find /etc/letsencrypt/live /etc/letsencrypt/archive -type d -exec chmod 0750 {} +
sudo find /etc/letsencrypt/live /etc/letsencrypt/archive -type f -exec chmod 0640 {} +

# Renew TLS certificates safely with pre/post hooks for standalone validation
sudo tee /etc/cron.d/emmettkotlikoff-certbot > /dev/null << 'EOF'
SHELL=/bin/bash
PATH=/usr/local/sbin:/usr/local/bin:/sbin:/bin:/usr/sbin:/usr/bin
1 0 1,10,20 * * root certbot renew --quiet --pre-hook "systemctl stop emmettkotlikoff.com.service" --post-hook "systemctl start emmettkotlikoff.com.service"
EOF
sudo chmod 0644 /etc/cron.d/emmettkotlikoff-certbot

# Prepare root-owned artifact directory so the unprivileged web user cannot overwrite binaries
sudo install -d -o root -g ekotlikoff -m 0755 /home/ekotlikoff/bin
sudo install -d -o ekotlikoff -g ekotlikoff -m 0700 /home/ekotlikoff/.gofit

# Create hardened systemd services (also reconciled automatically by watcher)
sudo tee /etc/systemd/system/chessengine.service > /dev/null << 'EOF'
[Unit]
Description=chessengine
ConditionPathExists=/home/ekotlikoff/bin/chess_engine
After=network.target

[Service]
Type=simple
User=ekotlikoff
Group=ekotlikoff
WorkingDirectory=/home/ekotlikoff/
ExecStart=/home/ekotlikoff/bin/chess_engine
NoNewPrivileges=true
PrivateTmp=true
ProtectSystem=full
ProtectHome=read-only
Restart=on-failure
RestartSec=15
StandardOutput=syslog
StandardError=syslog
SyslogIdentifier=chessengine

[Install]
WantedBy=multi-user.target
EOF

sudo tee /etc/systemd/system/emmettkotlikoff.com.service > /dev/null << 'EOF'
[Unit]
Description=emmettkotlikoff.com
ConditionPathExists=/home/ekotlikoff/bin/website
After=network.target

[Service]
Type=simple
User=ekotlikoff
Group=emmettkotlikoff_cert
WorkingDirectory=/home/ekotlikoff/
ExecStart=/home/ekotlikoff/bin/website
Environment="ENV=prod"
Environment="REDIRECT_HTTP=true"
AmbientCapabilities=CAP_NET_BIND_SERVICE
CapabilityBoundingSet=CAP_NET_BIND_SERVICE
NoNewPrivileges=true
PrivateTmp=true
ProtectSystem=full
Restart=on-failure
RestartSec=15
StandardOutput=syslog
StandardError=syslog
SyslogIdentifier=gochess

[Install]
WantedBy=multi-user.target
EOF

sudo tee /etc/systemd/system/watcher.service > /dev/null << 'EOF'
[Unit]
Description=watcher
ConditionPathExists=/usr/local/bin/watcher
After=network.target

[Service]
Type=simple
User=root
Group=root
WorkingDirectory=/var/lib
ExecStart=/usr/local/bin/watcher
Environment="WATCHER_BIN_PATH=/usr/local/bin/watcher"
PrivateTmp=true
Restart=on-failure
RestartSec=15
StandardOutput=syslog
StandardError=syslog
SyslogIdentifier=watcher

[Install]
WantedBy=multi-user.target
EOF

sudo systemctl daemon-reload

