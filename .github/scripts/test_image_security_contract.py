#!/usr/bin/env python3
"""Regression tests for immutable image vulnerability-scanning contracts."""

from __future__ import annotations

import re
import unittest
from pathlib import Path


REPO_ROOT = Path(__file__).resolve().parents[2]
TRIVY_SHA = "ed142fd0673e97e23eac54620cfb913e5ce36c25"
GRYPE_SHA = "27805bf3b4e84b4a5c980df22ed233c00390a439"


class ImageSecurityContractTest(unittest.TestCase):
    def test_alpine_packages_are_version_pinned(self) -> None:
        backend = (REPO_ROOT / "blog-backend" / "Dockerfile").read_text(encoding="utf-8")
        seed = (REPO_ROOT / "seed" / "Dockerfile").read_text(encoding="utf-8")
        frontend = (REPO_ROOT / "blog-frontend" / "Dockerfile").read_text(encoding="utf-8")

        self.assertIn("ca-certificates=20261020-r0", backend)
        self.assertIn("tzdata=2026f-r0", backend)
        self.assertIn("ca-certificates=20261020-r0", seed)
        self.assertIn("zlib=1.4-r0", backend)
        self.assertIn("zlib=1.4-r0", seed)
        self.assertIn("pcre2=10.49-r0", frontend)
        self.assertIn("zlib=1.4-r0", frontend)
        self.assertNotIn("apk add --no-cache ca-certificates tzdata", backend)
        self.assertNotRegex(seed, r"apk --no-cache add ca-certificates(?:\s|$)")

    def test_openssl_security_floor_in_alpine_stages(self) -> None:
        for component in ("blog-backend", "seed", "blog-frontend"):
            dockerfile = (REPO_ROOT / component / "Dockerfile").read_text(encoding="utf-8")
            stages = re.split(r"(?m)^FROM ", dockerfile)[1:]
            self.assertEqual(len(stages), 2, component)
            # The Node builder does not ship in the frontend image. Go builders
            # and all three final Alpine-based images must be patched.
            for stage in (stages[1:] if component == "blog-frontend" else stages):
                for package in ("libcrypto3", "libssl3"):
                    with self.subTest(component=component, stage=stage.splitlines()[0], package=package):
                        pins = re.findall(
                            rf"\b{package}=(\d+)\.(\d+)\.(\d+)-r(\d+)(?=\s|$)",
                            stage,
                        )
                        self.assertEqual(len(pins), 1, "missing or ambiguous exact package pin")
                        self.assertGreaterEqual(tuple(map(int, pins[0])), (3, 5, 9, 1))

    def test_openssl_pins_match_across_alpine_stages(self) -> None:
        versions = set()
        for component in ("blog-backend", "seed", "blog-frontend"):
            dockerfile = (REPO_ROOT / component / "Dockerfile").read_text(encoding="utf-8")
            stages = re.split(r"(?m)^FROM ", dockerfile)[1:]
            for stage in (stages[1:] if component == "blog-frontend" else stages):
                for package in ("libcrypto3", "libssl3"):
                    pins = re.findall(rf"\b{package}=(\d+\.\d+\.\d+-r\d+)(?=\s|$)", stage)
                    self.assertEqual(len(pins), 1, (component, package))
                    versions.add(pins[0])
        self.assertEqual(len(versions), 1, "OpenSSL package revisions must stay synchronized")

    def test_busybox_security_floor_and_matching_pins_in_alpine_stages(self) -> None:
        versions = set()
        for component in ("blog-backend", "seed", "blog-frontend"):
            dockerfile = (REPO_ROOT / component / "Dockerfile").read_text(encoding="utf-8")
            stages = re.split(r"(?m)^FROM ", dockerfile)[1:]
            self.assertEqual(len(stages), 2, component)
            for stage in (stages[1:] if component == "blog-frontend" else stages):
                for package in ("busybox", "busybox-binsh", "ssl_client"):
                    with self.subTest(component=component, stage=stage.splitlines()[0], package=package):
                        pins = re.findall(
                            rf"\\b{package}=(\\d+)\\.(\\d+)\\.(\\d+)-r(\\d+)(?=\\s|$)",
                            stage,
                        )
                        self.assertEqual(len(pins), 1, "missing or ambiguous exact package pin")
                        version = tuple(map(int, pins[0]))
                        self.assertGreaterEqual(version, (1, 37, 0, 32), "CVE-2026-140044")
                        versions.add(version)
        self.assertEqual(len(versions), 1, "BusyBox package revisions must stay synchronized")

    def test_static_frontend_uses_immutable_minimal_runtime(self) -> None:
        frontend = (REPO_ROOT / "blog-frontend" / "Dockerfile").read_text(encoding="utf-8")
        runtime = re.search(
            r"(?m)^FROM nginx:(\d+)\.(\d+)\.(\d+)-alpine-slim@sha256:[0-9a-f]{64}$",
            frontend,
        )
        self.assertIsNotNone(runtime, "pin a patched Nginx version and immutable index")
        self.assertGreaterEqual(tuple(map(int, runtime.groups())), (1, 30, 7))
        self.assertIn("USER nginx\n\nRUN nginx -t", frontend)
        # Actual package absence and HTTP behavior are tested against the built image.
        for package in ("libxml2", "libxslt", "libexpat", "libpng", "tiff", "nghttp2-libs"):
            self.assertNotIn(f"{package}=", frontend)

    def test_pull_request_images_run_both_scanners(self) -> None:
        workflow = (REPO_ROOT / ".github" / "workflows" / "images.yml").read_text(
            encoding="utf-8"
        )
        self.assertIn(f"aquasecurity/trivy-action@{TRIVY_SHA}", workflow)
        self.assertIn(f"anchore/scan-action@{GRYPE_SHA}", workflow)
        self.assertIn("severity: HIGH,CRITICAL", workflow)
        self.assertIn("severity-cutoff: high", workflow)
        self.assertIn("local/gouno-blog-${{ matrix.name }}:${{ github.sha }}", workflow)
        self.assertIn("    strategy:\n      fail-fast: false\n", workflow)
        self.assertIn("bash .github/scripts/test_frontend_image_runtime.sh", workflow)

    def test_published_images_are_scanned_by_immutable_digest(self) -> None:
        workflow = (
            REPO_ROOT / ".github" / "workflows" / "publish-images.yml"
        ).read_text(encoding="utf-8")

        for image in (
            "gouno-blog-backend",
            "gouno-blog-frontend",
            "gouno-blog-seed",
        ):
            digest_ref = (
                "${{ env.REGISTRY }}/${{ github.repository_owner }}/"
                + image
                + "@${{ steps.build.outputs.digest }}"
            )
            self.assertGreaterEqual(workflow.count(digest_ref), 2)

        self.assertEqual(workflow.count(f"aquasecurity/trivy-action@{TRIVY_SHA}"), 3)
        self.assertEqual(workflow.count(f"anchore/scan-action@{GRYPE_SHA}"), 3)
    def test_published_images_verify_exact_keyless_workflow_identity(self) -> None:
        workflow = (
            REPO_ROOT / ".github" / "workflows" / "publish-images.yml"
        ).read_text(encoding="utf-8")
        self.assertEqual(workflow.count("      - name: Sign immutable image digest"), 3)
        self.assertEqual(workflow.count("      - name: Verify immutable image signature"), 3)
        self.assertEqual(
            workflow.count("        run: bash .github/scripts/verify_image_signature.sh"),
            3,
        )
        for kind in ("backend", "frontend", "seed"):
            signer = (
                "      - name: Sign immutable image digest\n"
                "        env:\n"
                "          IMAGE: ${{ env.REGISTRY }}/${{ github.repository_owner }}/gouno-blog-"
                + kind + "\n"
                "          DIGEST: ${{ steps.build.outputs.digest }}\n"
                '        run: cosign sign --yes "${IMAGE}@${DIGEST}"'
            )
            verifier = (
                "      - name: Verify immutable image signature\n"
                "        env:\n"
                f"          IMAGE_KIND: {kind}\n"
                "          IMAGE: ${{ env.REGISTRY }}/${{ github.repository_owner }}/gouno-blog-"
                + kind + "\n"
                "          DIGEST: ${{ steps.build.outputs.digest }}\n"
                "        run: bash .github/scripts/verify_image_signature.sh"
            )
            self.assertEqual(workflow.count(signer), 1, kind)
            self.assertEqual(workflow.count(verifier), 1, kind)
            self.assertLess(workflow.index(signer), workflow.index(verifier), kind)
            self.assertLess(
                workflow.index(verifier),
                workflow.index("      - name: Record immutable image digest", workflow.index(verifier)),
                kind,
            )


if __name__ == "__main__":
    unittest.main()
