#!/bin/sh
# Checks a container image by starting it much as the docker driver does: as a user it doesn't know, without
# a network or capabilities, and with a file system it can't write to. A cuda variant has no GPU here, so
# only what works without one is checked.
#   sh images/containers/check.sh <image> <pytorch-notebook|llama-endpoint> <cpu|cuda>
set -eu
ref=$1 image=$2 variant=$3
run() {
	docker run --rm --network none --cap-drop ALL --security-opt no-new-privileges --read-only --user 12345:12345 \
		--tmpfs /tmp:exec,mode=1777 --tmpfs /work:exec,mode=1777 --workdir /work --env HOME=/tmp --env USER=einsora "$@"
}
case $image in
pytorch-notebook)
	run --env "VARIANT=$variant" --entrypoint python3 "$ref" -c '
import http.client, os, socket, subprocess, time
import torch
x = torch.rand(300, 300)
assert torch.isfinite(torch.linalg.solve(x + 300 * torch.eye(300), x)).all()
assert (torch.version.cuda is not None) == (os.environ["VARIANT"] == "cuda"), torch.version.cuda
class Local(http.client.HTTPConnection):
    def connect(self):
        self.sock = socket.socket(socket.AF_UNIX)
        self.sock.connect("/tmp/jupyter.sock")
env = dict(os.environ, JUPYTER_TOKEN="secret", JUPYTER_RUNTIME_DIR="/tmp/runtime")
server = subprocess.Popen(["jupyter", "lab", "--no-browser", "--ServerApp.sock=/tmp/jupyter.sock", "--ServerApp.root_dir=/work"], env=env)
def ask(path):
    c = Local("localhost", timeout=10)
    c.request("GET", path, headers={"Authorization": "token secret"})
    return c.getresponse().status
for _ in range(120):
    try:
        status = ask("/api/status")
        break
    except OSError:
        assert server.poll() is None, "JupyterLab ended"
        time.sleep(0.5)
assert status == 200 and ask("/lab") == 200, status
server.terminate()
print("torch", torch.__version__, "and JupyterLab work")
'
	;;
llama-endpoint)
	run --entrypoint /app/llama-server "$ref" --version
	run --entrypoint python3 "$ref" -c 'import boto3, huggingface_hub; print("the worker has what it needs")'
	if [ "$variant" = cuda ]; then
		run --entrypoint sh "$ref" -c 'ls /app/libggml-cuda.so'
	fi
	;;
*)
	echo "there's no check for $image" >&2
	exit 1
	;;
esac
echo "$ref works"
