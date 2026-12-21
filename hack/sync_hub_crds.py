"""Stage the two generated hub APIs without changing bundle or CSV ownership."""

import argparse
from pathlib import Path
import re
import subprocess
import tempfile

import yaml


GROUP = "hub.openshift.io"
KINDS = ("HubConfig", "SpokeCluster")
DEST = Path(__file__).resolve().parents[1] / "config/hub/crd/bases"


def validate_identity(data, kind, plural):
    crd = yaml.safe_load(data)
    spec = crd["spec"]
    if not (
        crd["apiVersion"] == "apiextensions.k8s.io/v1"
        and crd["kind"] == "CustomResourceDefinition"
        and crd["metadata"]["name"] == f"{plural}.{GROUP}"
        and spec["group"] == GROUP
        and spec["scope"] == "Cluster"
        and spec["names"]["plural"] == plural
        and spec["names"]["kind"] == kind
    ):
        raise ValueError(f"not the expected cluster-scoped {kind} CRD")


def sync(repo, revision, dest):
    if not revision:
        raise ValueError("set HUB_COMMIT to a full lightspeed-hub commit SHA or branch name")
    pinned = bool(re.fullmatch(r"[0-9a-fA-F]{40}", revision))
    ref = revision.lower() if pinned else f"refs/heads/{revision}"
    if not pinned and subprocess.run(["git", "check-ref-format", ref]).returncode:
        raise ValueError(f"invalid HUB_COMMIT branch name: {revision}")
    if Path(repo).is_dir():
        repo = str(Path(repo).resolve())
    with tempfile.TemporaryDirectory() as tmp:
        def git(*args):
            return subprocess.check_output(["git", "-C", tmp, *args])

        git("init", "-q")
        git("fetch", "-q", "--depth=1", "--no-tags", "--", repo, ref)
        commit = git("rev-parse", "FETCH_HEAD^{commit}").decode().strip()
        if pinned and commit != ref:
            raise ValueError("fetched revision does not match HUB_COMMIT")
        print(f"Resolved {revision} to {commit}", flush=True)
        files = {}
        for kind in KINDS:
            plural = kind.lower() + "s"
            name = f"{GROUP}_{plural}.yaml"
            data = git("show", f"{commit}:config/crd/bases/{name}")
            try:
                validate_identity(data, kind, plural)
            except (ValueError, TypeError, AttributeError, KeyError, yaml.YAMLError) as err:
                raise ValueError(f"{name}: incompatible generated CRD: {err}") from err
            files[name] = data

    # Copy verbatim, and only after both blobs have the expected CRD identities.
    dest.mkdir(parents=True, exist_ok=True)
    for name, data in files.items():
        (dest / name).write_bytes(data)


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("repo")
    parser.add_argument("revision", help="full commit SHA or branch name")
    args = parser.parse_args()
    try:
        sync(args.repo, args.revision, DEST)
    except (OSError, ValueError, subprocess.CalledProcessError) as exc:
        parser.exit(1, f"sync-hub-crds: {exc}\n")
    print(f"Synced hub CRD inputs into {DEST}")
