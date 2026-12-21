"""Offline tests for make sync-hub-crds. No release manifests are used."""

from pathlib import Path
import shutil
import subprocess
import sys
import tempfile
import unittest

import yaml


def fixture(kind, plural):
    return {
        "apiVersion": "apiextensions.k8s.io/v1", "kind": "CustomResourceDefinition",
        "metadata": {"name": f"{plural}.hub.openshift.io"},
        "spec": {"group": "hub.openshift.io", "scope": "Cluster",
                 "names": {"kind": kind, "plural": plural}, "versions": [{
                     "name": "v1beta1", "served": True, "storage": True,
                     "schema": {"openAPIV3Schema": {"type": "object"}},
                 }]},
    }


class SyncTest(unittest.TestCase):
    def setUp(self):
        temp = tempfile.TemporaryDirectory()
        self.addCleanup(temp.cleanup)
        self.root = Path(temp.name)
        self.source = self.root / "upstream/config/crd/bases"
        self.source.mkdir(parents=True)
        self.git("init", "-q")
        self.script = self.root / "operator/hack/sync_hub_crds.py"
        self.script.parent.mkdir(parents=True)
        shutil.copy(Path(__file__).with_name(self.script.name), self.script)
        self.dest = self.root / "operator/config/hub/crd/bases"
        self.hub = self.source / "hub.openshift.io_hubconfigs.yaml"
        self.spoke = self.source / "hub.openshift.io_spokeclusters.yaml"
        self.hub.write_text(yaml.safe_dump(fixture("HubConfig", "hubconfigs")))
        self.spoke.write_text(yaml.safe_dump(fixture("SpokeCluster", "spokeclusters")))
        self.pin = self.commit()

    def git(self, *args):
        return subprocess.check_output(["git", "-C", self.root / "upstream", *args], text=True).strip()

    def commit(self):
        self.git("add", "-A")
        self.git("-c", "user.name=Test", "-c", "user.email=test@example.com", "commit", "-qm", "fixture")
        return self.git("rev-parse", "HEAD")

    def sync(self, pin, error=None):
        run = subprocess.run([sys.executable, self.script, self.root / "upstream", pin],
                             capture_output=True, text=True)
        if error is None:
            self.assertEqual(run.returncode, 0, run.stderr)
        else:
            self.assertNotEqual(run.returncode, 0)
            self.assertIn(error, run.stderr)
        return run.stdout

    def test_exact_repeatable_sync(self):
        expected = {p.name: p.read_bytes() for p in (self.hub, self.spoke)}
        self.spoke.unlink()
        self.commit()  # HEAD no longer contains both files; sync must still use the pin.
        for _ in range(2):
            self.sync(self.pin)
            self.assertEqual({p.name: p.read_bytes() for p in self.dest.iterdir()}, expected)

    def test_branch_tip_and_replay(self):
        branch = "dev/ols-4659"
        self.git("checkout", "-qb", branch)
        original = {p.name: p.read_bytes() for p in (self.hub, self.spoke)}
        self.assertIn(self.pin, self.sync(branch))
        for p in (self.hub, self.spoke):
            p.write_bytes(b"# updated\n" + p.read_bytes())
        latest = self.commit()
        self.assertIn(latest, self.sync(branch))
        for p in (self.hub, self.spoke):
            self.assertEqual((self.dest / p.name).read_bytes(), p.read_bytes())
        self.sync(self.pin)
        self.assertEqual({p.name: p.read_bytes() for p in self.dest.iterdir()}, original)

    def test_bad_pins_and_missing_file(self):
        for pin in ("", "bad..branch"):
            self.sync(pin, "HUB_COMMIT")
        self.sync("missing-branch", "refs/heads/missing-branch")
        self.spoke.unlink()
        self.sync(self.commit(), self.spoke.name)
        self.assertFalse(self.dest.exists())

    def test_wrong_second_crd_preserves_both_inputs(self):
        self.sync(self.pin)
        originals = {p: p.read_bytes() for p in (self.hub, self.spoke)}
        self.hub.write_bytes(b"# updated\n" + originals[self.hub])
        self.spoke.write_bytes(self.hub.read_bytes())
        self.sync(self.commit(), "not the expected cluster-scoped SpokeCluster CRD")
        for p, data in originals.items():
            self.assertEqual((self.dest / p.name).read_bytes(), data)


if __name__ == "__main__":
    unittest.main()
