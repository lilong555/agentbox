#!/usr/bin/env bash
set -euo pipefail
cd /opt/agentbox
mkdir -p /var/lib/agentbox/rootfs /opt/cni/bin /sys/fs/cgroup/lab-host
# A nested Docker cgroup must be empty before delegating domain controllers.
while read -r task_pid; do
  echo "$task_pid" > /sys/fs/cgroup/lab-host/cgroup.procs 2>/dev/null || true
done < /sys/fs/cgroup/cgroup.procs
echo '+cpu +memory +pids' > /sys/fs/cgroup/cgroup.subtree_control
tar -xf .cache/rootfs.tar -C /var/lib/agentbox/rootfs
if [[ ${AGENTBOX_FLASK:-0} == 1 ]]; then
  python3 tests/flask_cases.py install
fi
ip address add 93.184.216.34/32 dev lo
printf '\n93.184.216.34 example.com api.example.com nested.api.example.com blocked.example.com new.example.org\n127.0.0.1 private.example.com\n169.254.169.254 metadata.example.com\n' >> /etc/hosts
openssl req -x509 -newkey rsa:2048 -nodes -keyout /tmp/lab-key.pem \
  -out /tmp/lab-cert.pem -days 1 -subj '/CN=example.com' \
  -addext 'subjectAltName=DNS:example.com,DNS:api.example.com,DNS:nested.api.example.com,DNS:blocked.example.com,DNS:new.example.org' >/dev/null 2>&1
cat /tmp/lab-cert.pem >> /etc/ssl/certs/ca-certificates.crt
cat /tmp/lab-cert.pem >> /var/lib/agentbox/rootfs/etc/ssl/certs/ca-certificates.crt
if [ "${AGENTBOX_LAB_BACKEND:-containerd}" = containerd ]; then
  install -m 755 bin/containerd bin/ctr /usr/local/bin/
  ln -sf /opt/gvisor/containerd-shim-runsc-v1 /usr/local/bin/containerd-shim-runsc-v1
  containerd --config deploy/containerd-lab.toml > artifacts/containerd.log 2>&1 &
  echo "$!" > /tmp/agentbox-containerd.pid
  for _ in {1..100}; do
    if ctr --address /run/agentbox-containerd/containerd.sock version >/dev/null 2>&1; then break; fi
    sleep .1
  done
  python3 tests/oci_fixture.py
  ctr --address /run/agentbox-containerd/containerd.sock --namespace agentbox images import --local --snapshotter "${AGENTBOX_LAB_SNAPSHOTTER:-native}" /tmp/agentbox-image.tar
fi
python3 tests/network_fixture.py &
export AGENTBOX_TEST_SECRET=synthetic-host-secret-for-test
install -m 755 bin/agentbox /usr/local/bin/agentbox
install -m 755 bin/ptp bin/host-local /opt/cni/bin/
python3 - <<'PY'
import json, os
cfg = json.load(open("deploy/config.example.json"))
cfg["platform"] = os.environ.get("AGENTBOX_LAB_PLATFORM", "ptrace")
cfg["runtime_backend"]=os.environ.get("AGENTBOX_LAB_BACKEND","containerd")
cfg["containerd_address"]="/run/agentbox-containerd/containerd.sock"
cfg["snapshotter"]=os.environ.get("AGENTBOX_LAB_SNAPSHOTTER","native")
cfg["create_concurrency"]=int(os.environ.get("AGENTBOX_LAB_CREATORS","1"))
cfg["image"]="docker.io/library/agentbox-lab:local"
cfg["network_policy"]={"mode":"allowlist","egress":[{"action":"allow","target":host} for host in ["example.com","api.example.com","private.example.com"]]}
cfg["credentials"]={"test":{"url":"https://api.example.com/credential", "method":"POST", "secret_env":"AGENTBOX_TEST_SECRET", "prefix":"Bearer "}}
json.dump(cfg, open("/tmp/agentbox-lab.json", "w"))
PY
export AGENTBOX_CONFIG=/tmp/agentbox-lab.json
agentbox doctor --config "$AGENTBOX_CONFIG"
if [ "${AGENTBOX_LAB_MODE:-test}" = serve ]; then
  exec agentbox serve --config "$AGENTBOX_CONFIG"
fi
if [ "${AGENTBOX_LAB_MODE:-test}" = benchmark ]; then
  exec python3 -u tests/control_latency.py
fi
if [ "${AGENTBOX_LAB_MODE:-test}" = startup ]; then
  exec python3 -u tests/startup.py
fi
if [ "${AGENTBOX_LAB_MODE:-test}" = rollback ]; then
  exec python3 -u tests/start_failure.py
fi
exec python3 tests/integration.py
