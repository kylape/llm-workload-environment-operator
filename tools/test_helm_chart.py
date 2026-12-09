"""Render the chart locally and verify operator configuration contracts."""

import json
from pathlib import Path
import subprocess
import tempfile
import unittest

import yaml


ROOT = Path(__file__).resolve().parents[1]
CHART = ROOT / "charts/llm-workload-environment-operator"


def render(values=None, namespace="chart-test", chart=CHART, api_versions=None):
    with tempfile.TemporaryDirectory() as directory:
        path = Path(directory) / "values.yaml"
        path.write_text(yaml.safe_dump(values or {}))
        command = ["helm", "template", "lwe", str(chart), "--namespace", namespace,
                   "--kube-version", "1.29.0", "--values", str(path)]
        for group in api_versions or []:
            command += ["--api-versions", group]
        return subprocess.run(
            command,
            capture_output=True, text=True,
        )


def resources(values=None, **kwargs):
    result = render(values, **kwargs)
    if result.returncode:
        raise AssertionError(result.stderr)
    return [obj for obj in yaml.safe_load_all(result.stdout) if obj]


def deployment(objects):
    return next(obj for obj in objects if obj["kind"] == "Deployment")


def environment(objects):
    container = deployment(objects)["spec"]["template"]["spec"]["containers"][0]
    return {item["name"]: item["value"] for item in container["env"]}


class HelmChartTests(unittest.TestCase):
    def test_flavor_configuration_and_boolean_serialization(self):
        for platform, label in (("coreweave", "kueue.x-k8s.io/managed"),
                                ("openshift", "kueue.openshift.io/managed")):
            for admission, validation in ((True, True), (True, False), (False, True), (False, False)):
                with self.subTest(platform=platform, admission=admission, validation=validation):
                    labels = {label: "true", "team": "inference"}
                    values = {"platform": platform,
                              "argocd": {"namespace": "guest-registration"},
                              "kueue": {"admissionEnabled": admission, "admissionValidationEnabled": validation,
                                        "namespaceLabels": labels,
                                        "configRef": "queue-system:custom-config:settings.yaml"}}
                    env = environment(resources(values))
                    self.assertTrue(all(isinstance(value, str) for value in env.values()))
                    self.assertEqual(env["PLATFORM"], platform)
                    self.assertEqual(env["ARGOCD_NAMESPACE"], "guest-registration")
                    self.assertEqual(env["KUEUE_ADMISSION_ENABLED"], str(admission).lower())
                    self.assertEqual(env["KUEUE_ADMISSION_VALIDATION_ENABLED"], str(validation).lower())
                    self.assertEqual(json.loads(env["KUEUE_NAMESPACE_LABELS"]), labels)
                    self.assertEqual(env["KUEUE_CONFIG_REF"], "queue-system:custom-config:settings.yaml")

    def test_default_security_and_neutral_labels(self):
        objects = resources()
        env = environment(objects)
        self.assertEqual(env["PLATFORM"], "")
        self.assertEqual(env["ARGOCD_NAMESPACE"], "")
        self.assertEqual(env["KUEUE_ADMISSION_ENABLED"], "true")
        self.assertEqual(env["KUEUE_ADMISSION_VALIDATION_ENABLED"], "true")
        self.assertEqual(json.loads(env["KUEUE_NAMESPACE_LABELS"]), {})
        source = yaml.safe_load((ROOT / "config/manager/deployment.yaml").read_text())
        pod = deployment(objects)["spec"]["template"]["spec"]
        original = source["spec"]["template"]["spec"]
        for key in ("securityContext", "volumes", "terminationGracePeriodSeconds"):
            self.assertEqual(pod[key], original[key])
        for key in ("args", "ports", "securityContext", "resources", "volumeMounts",
                    "livenessProbe", "readinessProbe"):
            self.assertEqual(pod["containers"][0][key], original["containers"][0][key])
        self.assertIn("@sha256:", pod["containers"][0]["image"])

    def test_namespace_and_scheduling_overrides(self):
        values = {"replicaCount": 2, "imagePullSecrets": [{"name": "registry-auth"}],
                  "nodeSelector": {"node-type": "cpu"},
                  "tolerations": [{"key": "dedicated", "operator": "Exists"}],
                  "affinity": {"nodeAffinity": {}},
                  "resources": {"requests": {"cpu": "100m", "memory": "128Mi"}}}
        objects = resources(values, namespace="custom-operator")
        self.assertFalse(any(obj["kind"] == "Namespace" for obj in objects))
        for obj in objects:
            if obj["kind"] in ("ServiceAccount", "Deployment"):
                self.assertEqual(obj["metadata"]["namespace"], "custom-operator")
            if obj["kind"] == "ClusterRoleBinding":
                self.assertEqual(obj["subjects"][0]["namespace"], "custom-operator")
        dep = deployment(objects)
        self.assertEqual(dep["spec"]["replicas"], 2)
        pod = dep["spec"]["template"]["spec"]
        for key in ("imagePullSecrets", "nodeSelector", "tolerations", "affinity"):
            self.assertEqual(pod[key], values[key])
        self.assertEqual(pod["containers"][0]["resources"]["requests"], values["resources"]["requests"])

    def test_image_digest_takes_precedence_and_tag_is_supported(self):
        digest = "sha256:" + "a" * 64
        for image, expected in (({"repository": "registry.example/lwe", "tag": "v2", "digest": digest},
                                 f"registry.example/lwe@{digest}"),
                                ({"repository": "registry.example/lwe", "tag": "v2", "digest": ""},
                                 "registry.example/lwe:v2")):
            with self.subTest(image=image):
                dep = deployment(resources({"image": image}))
                self.assertEqual(dep["spec"]["template"]["spec"]["containers"][0]["image"], expected)

    def test_gateway_namespaces_env_is_optional_and_serialized(self):
        # Default: no GATEWAY_NAMESPACES env var; the operator falls back to
        # its built-in defaults.
        self.assertNotIn("GATEWAY_NAMESPACES", environment(resources()))
        env = environment(resources({"gatewayNamespaces": ["openshift-ingress", "custom-gw-ns"]}))
        self.assertEqual(env["GATEWAY_NAMESPACES"], "openshift-ingress,custom-gw-ns")

    def test_vcluster_node_selector_env_is_optional(self):
        # Default: no VCLUSTER_NODE_SELECTOR env var; placement is
        # unconstrained.
        self.assertNotIn("VCLUSTER_NODE_SELECTOR", environment(resources()))
        env = environment(resources({"vcluster": {"nodeSelector": "kubernetes.io/arch=amd64"}}))
        self.assertEqual(env["VCLUSTER_NODE_SELECTOR"], "kubernetes.io/arch=amd64")

    def test_namespace_pull_secret_env_is_optional(self):
        # Default: no NAMESPACE_PULL_SECRET env var; Namespace-mode
        # environments get no registry credential copy.
        self.assertNotIn("NAMESPACE_PULL_SECRET", environment(resources()))
        env = environment(resources({"namespacePullSecret": "llm-workload-environment-operator/rhai-pull-secret"}))
        self.assertEqual(
            env["NAMESPACE_PULL_SECRET"],
            "llm-workload-environment-operator/rhai-pull-secret",
        )

    def test_scc_renders_only_with_openshift_security_api(self):
        # On OpenShift (the security API is discoverable) the chart ships the
        # fixed-non-root-UID SCC for vCluster environments.
        objects = resources(None, api_versions=["security.openshift.io/v1"])
        sccs = [obj for obj in objects if obj["kind"] == "SecurityContextConstraints"]
        self.assertEqual(len(sccs), 1)
        scc = sccs[0]
        self.assertEqual(scc["metadata"]["name"], "llm-workload-environment-vcluster")
        self.assertEqual(scc["runAsUser"]["type"], "MustRunAsNonRoot")
        self.assertFalse(scc["allowPrivilegedContainer"])
        self.assertIn("ALL", scc["requiredDropCapabilities"])
        self.assertIn("persistentVolumeClaim", scc["volumes"])
        # On plain Kubernetes nothing renders: the API is absent.
        self.assertEqual([obj for obj in resources() if obj["kind"] == "SecurityContextConstraints"], [])

    def test_canonical_crd_and_clusterrole_permissions(self):
        objects = resources()
        crd = next(obj for obj in objects if obj["kind"] == "CustomResourceDefinition")
        canonical = yaml.safe_load((ROOT / "config/crd/bases/llm.redhat.com_llmworkloadenvironments.yaml").read_text())
        self.assertEqual(crd["spec"], canonical["spec"])
        roles = {obj["metadata"]["name"]: obj["rules"] for obj in objects if obj["kind"] == "ClusterRole"}
        expected = {}
        for path in (ROOT / "config/rbac").glob("*.yaml"):
            obj = yaml.safe_load(path.read_text())
            if obj["kind"] == "ClusterRole":
                expected[obj["metadata"]["name"]] = obj["rules"]
        self.assertEqual(roles, expected)
        # The operator grants each vCluster environment's syncer service
        # account use of the SCC; RBAC escalation prevention rejects that
        # Role unless the operator itself holds the permission.
        operator_rules = roles["llm-workload-environment-operator"]
        scc_rules = [r for r in operator_rules if "securitycontextconstraints" in r.get("resources", [])]
        self.assertEqual(len(scc_rules), 1)
        self.assertEqual(scc_rules[0]["verbs"], ["use"])
        self.assertEqual(scc_rules[0]["resourceNames"], ["llm-workload-environment-vcluster"])

    def test_crd_retention_policy_and_disabling_crd_rendering(self):
        before = resources()
        crd = next(obj for obj in before if obj["kind"] == "CustomResourceDefinition")
        annotations = crd["metadata"]["annotations"]
        self.assertEqual(annotations["helm.sh/resource-policy"], "keep")
        self.assertEqual(annotations["argocd.argoproj.io/sync-options"], "Prune=false,Delete=false")
        self.assertEqual(annotations["argocd.argoproj.io/sync-wave"], "-1")
        after = resources({"crds": {"create": False}})
        self.assertEqual([obj for obj in before if obj["kind"] != "CustomResourceDefinition"], after)

    def test_invalid_values_fail_before_rendering(self):
        invalid = [
            {"platform": "eks"},
            {"argocd": {"namespace": "Bad_Namespace"}},
            {"kueue": {"admissionEnabled": "false"}},
            {"kueue": {"admissionValidationEnabled": "false"}},
            {"kueue": {"namespaceLabels": {"managed": True}}},
            {"kueue": {"namespaceLabels": {"llm.redhat.com/environment": "other"}}},
            {"kueue": {"configRef": "namespace:name"}},
            {"image": {"digest": "sha256:bad"}},
            {"crds": {"create": "false"}},
            {"replicaCount": 0},
            {"argocd": {"namesapce": "typo"}},
            {"namespacePullSecret": "rhai-pull-secret"},
            {"namespacePullSecret": "klape-dev/nested/name"},
            {"namespacePullSecret": "klape-dev/"},
        ]
        for values in invalid:
            with self.subTest(values=values):
                result = render(values)
                self.assertNotEqual(result.returncode, 0)
                self.assertIn("schema", result.stderr)

    def test_hypershift_profiles_are_serialized_and_validated(self):
        self.assertEqual(json.loads(environment(resources())["HYPERSHIFT_CONFIG"]),
                         {"enabled": False, "profiles": {}})
        profile = {"releaseImage": "quay.io/example/release@sha256:" + "a" * 64,
                   "pullSecret": {"namespace": "operator", "name": "pull"},
                   "baseDomain": "apps.example.com", "apiServerAddress": "192.0.2.10",
                   "etcdStorageClass": "lvm", "workerStorageClass": "lvm",
                   "workerCores": 4, "workerMemory": "16Gi", "maxReplicas": 3}
        config = {"enabled": True, "profiles": {"default": profile}}
        self.assertEqual(json.loads(environment(resources({"hypershift": config}))["HYPERSHIFT_CONFIG"]), config)
        shared_profile = dict(profile, apiServerPublishingStrategy="SharedIngress")
        shared = {"enabled": True, "profiles": {"default": shared_profile}}
        self.assertEqual(json.loads(environment(resources({"hypershift": shared}))["HYPERSHIFT_CONFIG"]), shared)
        missing_worker_address = dict(shared_profile)
        del missing_worker_address["apiServerAddress"]
        self.assertNotEqual(render({"hypershift": {"profiles": {"default": missing_worker_address}}}).returncode, 0)
        routed_profile = dict(profile, apiServerPublishingStrategy="Route")
        del routed_profile["apiServerAddress"]
        routed = {"enabled": True, "profiles": {"default": routed_profile}}
        self.assertEqual(json.loads(environment(resources({"hypershift": routed}))["HYPERSHIFT_CONFIG"]), routed)
        self.assertNotEqual(render({"hypershift": {"profiles": {"default": dict(routed_profile, apiServerPublishingStrategy="NodePort")}}}).returncode, 0)
        self.assertNotEqual(render({"hypershift": {"profiles": {"default": dict(profile, apiServerPublishingStrategy="LoadBalancer")}}}).returncode, 0)
        for invalid in ({"enabled": "true"}, {"enabled": True},
                        {"profiles": {"bad_name": profile}},
                        {"profiles": {"default": dict(profile, releaseImage="release:latest")}},
                        {"profiles": {"default": dict(profile, workerCores=0)}},
                        {"profiles": {"default": dict(profile, secretData="secret")}}):
            with self.subTest(invalid=invalid):
                self.assertNotEqual(render({"hypershift": invalid}).returncode, 0)

    def test_packaged_chart_is_self_contained(self):
        with tempfile.TemporaryDirectory() as directory:
            subprocess.run(["helm", "package", str(CHART), "--destination", directory],
                           capture_output=True, text=True, check=True)
            archive = next(Path(directory).glob("*.tgz"))
            self.assertEqual(resources(chart=archive), resources())


if __name__ == "__main__":
    unittest.main()
