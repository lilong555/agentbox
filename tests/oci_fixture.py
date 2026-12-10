"""Build a local OCI image from the lab rootfs, including its ephemeral CA."""
import hashlib
import json
import subprocess
import io
import tarfile
from pathlib import Path

root = Path("/tmp/agentbox-oci")
blobs = root / "blobs" / "sha256"
blobs.mkdir(parents=True, exist_ok=True)
layer = Path("/tmp/agentbox-layer.tar")
subprocess.run(["tar", "-C", "/var/lib/agentbox/rootfs", "-cf", str(layer), "."], check=True)
with layer.open("rb") as f:
    layer_digest = hashlib.file_digest(f, "sha256").hexdigest()
layer_size = layer.stat().st_size
layer.rename(blobs / layer_digest)

def blob(value, media_type):
    data = json.dumps(value, separators=(",", ":")).encode()
    digest = hashlib.sha256(data).hexdigest()
    (blobs / digest).write_bytes(data)
    return {"mediaType": media_type, "digest": "sha256:" + digest, "size": len(data)}

config = blob({"architecture": "amd64", "os": "linux", "config": {},
               "rootfs": {"type": "layers", "diff_ids": ["sha256:" + layer_digest]}},
              "application/vnd.oci.image.config.v1+json")
manifest = blob({"schemaVersion": 2, "mediaType": "application/vnd.oci.image.manifest.v1+json", "config": config,
                 "layers": [{"mediaType": "application/vnd.oci.image.layer.v1.tar", "digest": "sha256:" + layer_digest, "size": layer_size}]},
                "application/vnd.oci.image.manifest.v1+json")
manifest["annotations"] = {"io.containerd.image.name": "docker.io/library/agentbox-lab:local",
                            "org.opencontainers.image.ref.name": "local"}
manifest["platform"]={"os":"linux","architecture":"amd64"}
(root / "oci-layout").write_text('{"imageLayoutVersion":"1.0.0"}')
(root / "index.json").write_text(json.dumps({"schemaVersion": 2, "manifests": [manifest]}))
subprocess.run(["tar", "-C", str(root), "-cf", "/tmp/agentbox-image.tar", "."], check=True)

# A registry-only layer exercises download + unpack instead of only resolving
# the manifest of the already imported image.
extra = io.BytesIO()
with tarfile.open(fileobj=extra, mode="w") as archive:
    content = b"downloaded through containerd Pull\n"
    item = tarfile.TarInfo("opt/agentbox-registry-marker")
    item.size = len(content)
    item.mode = 0o644
    archive.addfile(item, io.BytesIO(content))
data = extra.getvalue()
extra_digest = hashlib.sha256(data).hexdigest()
(blobs / extra_digest).write_bytes(data)
registry_config = blob({"architecture":"amd64","os":"linux","config":{},
                        "rootfs":{"type":"layers","diff_ids":["sha256:"+layer_digest,"sha256:"+extra_digest]}},
                       "application/vnd.oci.image.config.v1+json")
registry_manifest = blob({"schemaVersion":2,"mediaType":"application/vnd.oci.image.manifest.v1+json", "config":registry_config,
                          "layers":[{"mediaType":"application/vnd.oci.image.layer.v1.tar","digest":"sha256:"+layer_digest,"size":layer_size},
                                    {"mediaType":"application/vnd.oci.image.layer.v1.tar","digest":"sha256:"+extra_digest,"size":len(data)}]},
                         "application/vnd.oci.image.manifest.v1+json")
(root / "registry.json").write_text(json.dumps(registry_manifest))
