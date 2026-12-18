#!/bin/bash
# On a dedicated Ubuntu 24.04 amd64 worker only. The VM has no public listener.
set -euo pipefail
test "$(id -u)" = 0 && test "$(uname -m)" = x86_64
export DEBIAN_FRONTEND=noninteractive
root=/opt/gittok-reader
install -d -m 755 "$root" "$root/bin"
cd "$root"
apt-get -qq -o DPkg::Lock::Timeout=150 update
apt-get -qq -o DPkg::Lock::Timeout=150 install --no-install-recommends -y git curl python3-venv libgomp1 ca-certificates
for name in gittok-model gittok-reader; do
    getent passwd "$name" >/dev/null || useradd --system --no-create-home --shell /usr/sbin/nologin "$name"
done
fetch() {
    local path=$1 url=$2 digest=$3
    if echo "$digest  $path" | sha256sum --check --status 2>/dev/null; then return; fi
    curl -fLsS --retry 3 --connect-timeout 15 --max-time 520 --proto '=https' --proto-redir '=https' "$url" -o "$path.part"
    echo "$digest  $path.part" | sha256sum --check
    mv "$path.part" "$path"
}
fetch llama.tgz https://github.com/ggml-org/llama.cpp/releases/download/b13435/llama-b13435-bin-ubuntu-x64.tar.gz \
    019514439e3397a7c83686c3529132bfe75787e6fd9893214a1416b84763f045
tar --no-same-owner -xf llama.tgz --strip-components=1 -C bin
test -x bin/llama-server
fetch model.gguf https://huggingface.co/unsloth/Qwen3-4B-Instruct-2507-GGUF/resolve/a06e946bb6b655725eafa393f4a9745d460374c9/Qwen3-4B-Instruct-2507-Q4_K_M.gguf \
    3605803b982cb64aead44f6c1b2ae36e3acdb41d8e46c8a94c6533bc4c67e597
test -s requirements.txt
python3 -m venv env
env/bin/python -I -m pip --isolated install --disable-pip-version-check --require-hashes --only-binary=:all: --no-deps -r requirements.txt
env/bin/python -I -c 'import jedi, parso, pocketflow'
cat >/etc/systemd/system/gittok-model.service <<'UNIT'
[Unit]
Description=GitTok private repository model
After=local-fs.target

[Service]
User=gittok-model
WorkingDirectory=/opt/gittok-reader
Environment=LD_LIBRARY_PATH=/opt/gittok-reader/bin
ExecStart=/opt/gittok-reader/bin/llama-server -m /opt/gittok-reader/model.gguf --alias gittok-reader --host 127.0.0.1 --port 8819 -c 8192 -t 4 -np 1 --no-webui
Restart=on-failure
RestartSec=5
NoNewPrivileges=true
ProtectSystem=strict
ProtectHome=true
PrivateTmp=true
PrivateDevices=true
ProtectKernelTunables=true
ProtectControlGroups=true
CapabilityBoundingSet=
IPAddressDeny=any
IPAddressAllow=localhost
RestrictAddressFamilies=AF_INET AF_INET6 AF_UNIX
MemoryMax=6G
TasksMax=160

[Install]
WantedBy=multi-user.target
UNIT
systemctl daemon-reload
systemctl enable gittok-model.service
systemctl restart gittok-model.service
for i in $(seq 1 45); do
    if curl -fsS http://127.0.0.1:8819/health 2>/dev/null; then
        echo; systemctl is-active gittok-model
        exit 0
    fi
    sleep 2
done
journalctl -u gittok-model -n 15 --no-pager
exit 1
