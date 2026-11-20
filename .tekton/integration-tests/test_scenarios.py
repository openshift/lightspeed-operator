"""Offline checks for Konflux integration-test scenario triggers."""

import unittest
from pathlib import Path

import yaml

ROOT = Path(__file__).resolve().parents[2]
SCENARIOS = (
    Path(__file__).parent
    / "integration-test-scenarios/konflux-integration-test-scenarios.yaml"
)


class ScenarioTests(unittest.TestCase):
    def test_e2e_scenarios_remain_component_scoped(self):
        scenarios = [
            scenario
            for scenario in yaml.safe_load_all(SCENARIOS.read_text())
            if scenario["spec"]["application"] == "ols"
        ]
        self.assertEqual(len(scenarios), 23)
        names = {scenario["metadata"]["name"] for scenario in scenarios}
        self.assertIn("operator-e2e-tests-423", names)
        self.assertIn("operator-upgrade-e2e-tests-423", names)
        for scenario in scenarios:
            with self.subTest(name=scenario["metadata"]["name"]):
                expected = (
                    "component_lightspeed-operator"
                    if scenario["metadata"]["name"].endswith("-direct")
                    else "component_bundle"
                )
                self.assertEqual(
                    [context["name"] for context in scenario["spec"]["contexts"]],
                    [expected],
                )
                resolver = scenario["spec"]["resolverRef"]["params"]
                path = next(param["value"] for param in resolver if param["name"] == "pathInRepo")
                pipeline_path = ROOT / path
                self.assertTrue(pipeline_path.is_file(), path)
                pipeline = yaml.safe_load(pipeline_path.read_text())
                tasks = {task["name"]: task for task in pipeline["spec"]["tasks"]}
                gate = "check-snapshot-component"
                self.assertIn(gate, tasks)
                gate_spec = tasks[gate]["taskSpec"]
                self.assertIn("matches", [result["name"] for result in gate_spec["results"]])
                self.assertIn("event-type", [result["name"] for result in gate_spec["results"]])
                self.assertIn(
                    "metadata.labels['pipelinesascode.tekton.dev/event-type']", str(gate_spec)
                )
                script = gate_spec["steps"][0]["script"]
                self.assertEqual(script.count('> "$(results.matches.path)"'), 2)
                self.assertNotIn("$(step.results.matches.path)", script)
                self.assertIn(
                    "metadata.labels['appstudio.openshift.io/component']",
                    str(tasks[gate]),
                )
                self.assertEqual(
                    tasks["provision-ephemeral-cluster"]["when"],
                    [{
                        "input": f"$(tasks.{gate}.results.matches)",
                        "operator": "in",
                        "values": ["true"],
                    }, {
                        "input": f"$(tasks.{gate}.results.event-type)",
                        "operator": "notin",
                        "values": ["push"],
                    }],
                )
                self.assertEqual(
                    pipeline["spec"]["finally"][-1]["when"],
                    tasks["provision-ephemeral-cluster"]["when"],
                )


if __name__ == "__main__":
    unittest.main()
