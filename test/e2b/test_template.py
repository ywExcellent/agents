"""Provider-independent Template E2E tests against the community E2B API.

Static image-only submissions require neither Checkpoint nor artifacts acceleration.
Use the HTTP build protocol across all supported SDK versions, and the existing
SDK for actual Sandbox delivery and runtime commands.
"""
import hashlib
import io
import json
import os
import subprocess
import tarfile
import time
import uuid

import pytest
import requests
from e2b_code_interpreter import Sandbox

from utils import SDK_REQUEST_TIMEOUT_SECONDS, get_sandbox_cr


# Reuse the business image already loaded by the community E2B workflows.
TEMPLATE_IMAGE = os.environ.get(
    "TEMPLATE_E2E_IMAGE",
    "registry-ap-southeast-1.ack.aliyuncs.com/acs/code-interpreter:v1.6",
)
POLL_TIMEOUT = 90


def eventually(read, predicate, description):
    deadline = time.monotonic() + POLL_TIMEOUT
    while True:
        result = read()
        if predicate(result):
            return result
        if time.monotonic() >= deadline:
            pytest.fail(f"{description}: last observed value {result!r}")
        time.sleep(1)


def resource_by_name(kind, name):
    result = subprocess.run(
        ["kubectl", "get", kind, "-A", "--field-selector", f"metadata.name={name}", "-o", "json"],
        check=True, capture_output=True, text=True, timeout=30,
    )
    items = json.loads(result.stdout)["items"]
    assert len(items) <= 1, f"unexpected duplicate {kind} named {name}"
    return items[0] if items else None


@pytest.fixture
def template_api(config, sandbox_context, request):
    # Names are isolated even when different tests share a namespace.
    name = f"e2e-template-{uuid.uuid4().hex[:16]}"
    sandbox_context.add_log_grep(name)

    with requests.Session() as session:
        session.headers.update({
            "X-API-Key": config.api_key,
            "x-request-id": sandbox_context.request_id,
        })

        def api(method, path, expected=200, **kwargs):
            response = session.request(
                method, f"{config.api_url.rstrip('/')}{path}",
                timeout=SDK_REQUEST_TIMEOUT_SECONDS, **kwargs,
            )
            allowed = (expected,) if isinstance(expected, int) else expected
            assert response.status_code in allowed, (
                f"{method} {path}: expected {expected}, "
                f"got {response.status_code}: {response.text}"
            )
            return response

        yield name, api

        if config.debug and getattr(request.node, "rep_call", None) and request.node.rep_call.failed:
            return
        api("DELETE", f"/templates/{name}", 204)
        wait_missing(api, f"/templates/aliases/{name}")


def reserve(api, name, memory=1024, tags=()):
    body = api("POST", "/v3/templates", 202, json={
        "name": name, "cpuCount": 1, "memoryMB": memory, "tags": list(tags),
    }).json()
    assert body["templateID"] == name
    assert body["public"] is False
    assert body["names"] == [name]
    assert set(body["tags"]) == {"default", *tags}
    build_id = body["buildID"]
    assert build_id
    # The reservation write is synchronous, but subsequent reads use an informer.
    eventually(
        lambda: api("GET", f"/templates/{name}/builds/{build_id}/status", (200, 404)),
        lambda response: response.status_code == 200,
        f"Build {build_id} visible",
    )
    return build_id


def build_status(api, name, build_id):
    return api("GET", f"/templates/{name}/builds/{build_id}/status").json()


def wait_ready(api, name, build_id):
    def read():
        status = build_status(api, name, build_id)
        assert status["status"] != "error", f"build failed: {status}"
        return status

    status = eventually(read, lambda value: value["status"] == "ready", f"Build {build_id} Ready")
    assert status["templateID"] == name
    assert status["buildID"] == build_id
    assert status["logs"] == status["logEntries"] == []


def submit(api, name, build_id, image=TEMPLATE_IMAGE, expected=202):
    return api("POST", f"/v2/templates/{name}/builds/{build_id}", expected, json={
        "fromImage": image, "steps": [],
    })


def assert_default(api, name, build_id, status="ready", count=1):
    detail = api("GET", f"/v2/templates/{name}").json()
    assert detail["templateID"] == name
    assert detail["buildCount"] == count
    assert detail["buildStatus"] == status
    assert detail["defaultBuild"]["buildID"] == build_id


def wait_missing(api, path):
    eventually(
        lambda: api("GET", path, (200, 404)),
        lambda response: response.status_code == 404,
        f"{path} no longer visible",
    )


def wait_deleted(kind, name):
    eventually(
        lambda: resource_by_name(kind, name),
        lambda value: value is None,
        f"{kind} {name} deleted",
    )


def test_template_draft_deletion(template_api, sandbox_context):
    name, api = template_api
    build_id = reserve(api, name, tags=("draft",))
    sandbox_context.add_log_grep(build_id)

    status = build_status(api, name, build_id)
    assert status["status"] == "waiting"
    detail = api("GET", f"/v2/templates/{name}").json()
    assert detail["buildStatus"] == "waiting"
    assert detail["buildCount"] == 1
    assert "defaultBuild" not in detail
    assert api("GET", f"/templates/aliases/{name}").json()["templateID"] == name
    api("POST", "/sandboxes", 400, json={"templateID": name, "timeout": 60})

    version = resource_by_name("sandboxtemplate", build_id)
    assert version is not None
    # Placeholder materialization is optional in community deployments. The
    # controller can delete a Draft even with no Build Sandbox or provider.
    box = resource_by_name("sandbox", build_id)
    if box is not None:
        assert any(
            owner["uid"] == version["metadata"]["uid"]
            for owner in box["metadata"].get("ownerReferences", [])
        )

    api("DELETE", f"/templates/{name}", 204)
    wait_deleted("sandboxtemplate", build_id)
    wait_deleted("sandbox", build_id)
    wait_missing(api, f"/templates/{name}/builds/{build_id}/status")
    wait_missing(api, f"/templates/aliases/{name}")
    api("DELETE", f"/templates/{name}", 204)


def test_template_static_build_versions_and_delivery(template_api, sandbox_context):
    name, api = template_api
    first = reserve(api, name, tags=("v1", "release"))
    sandbox_context.add_log_grep(first)
    submit(api, name, first)
    wait_ready(api, name, first)
    wait_deleted("sandbox", first)
    assert_default(api, name, first)

    # Identical submission is idempotent; a different image cannot mutate
    # the accepted definition even after the Build is Ready.
    submit(api, name, first)
    other_image = "busybox:1.37" if TEMPLATE_IMAGE != "busybox:1.37" else "busybox:1.36"
    submit(api, name, first, image=other_image, expected=409)

    # Kubernetes creationTimestamp has second-level precision. Ensure the
    # second reservation is strictly newer, not merely a Build ID tie.
    time.sleep(1.1)
    second = reserve(api, name, memory=768, tags=("v2", "release"))
    sandbox_context.add_log_grep(second)
    assert_default(api, name, first, status="waiting", count=2)
    assert api("GET", f"/templates/{name}").json()["builds"][0]["buildID"] == first
    assert api("GET", f"/templates/{name}/tags/exists", params={"tag": "v2"}).json()["exists"] is False

    submit(api, name, second)
    wait_ready(api, name, second)
    wait_deleted("sandbox", second)
    assert_default(api, name, second, count=2)
    catalog = api("GET", "/templates").json()
    entry = next(item for item in catalog if item["templateID"] == name)
    assert entry["buildID"] == second
    assert entry["buildCount"] == 2

    # Build history pages must contain both Builds exactly once. History
    # exposes effective tags while assignment listings retain both holders.
    history = f"/templates/{name}/builds"
    page = api("GET", history, params={"limit": 1})
    assert [build["buildID"] for build in page.json()] == [second]
    assert set(page.json()[0]["tags"]) == {"default", "v2", "release"}
    page = api("GET", history, params={"limit": 1, "nextToken": page.headers["X-Next-Token"]})
    assert [build["buildID"] for build in page.json()] == [first]
    assert page.json()[0]["tags"] == ["v1"]
    assert not page.headers.get("X-Next-Token")
    filtered = api("GET", history, params={"statuses": "ready", "tags": "release"}).json()
    assert [build["buildID"] for build in filtered] == [second]
    assignments = api("GET", f"/templates/{name}/tags/release/assignments", params={"limit": 1}).json()
    assert [entry["buildId"] for entry in assignments["data"]] == [second]
    next_page = api("GET", f"/templates/{name}/tags/release/assignments",
                    params={"limit": 1, "cursor": assignments["nextCursor"]}).json()
    assert [entry["buildId"] for entry in next_page["data"]] == [first]
    assert next_page["nextCursor"] is None

    assigned = api("POST", "/templates/tags", 201, json={
        "target": f"{name}:v1", "tags": ["stable"],
    }).json()
    assert assigned["buildID"] == first
    assert "stable" in assigned["tags"]
    tag_exists = f"/templates/{name}/tags/exists"
    eventually(
        lambda: api("GET", tag_exists, params={"tag": "stable"}).json(),
        lambda value: value["exists"], "stable tag visible",
    )
    assert api("GET", f"/templates/{name}/tags/count").json()["total"] == 4
    groups = api("GET", f"/templates/{name}/tags/groups", params={
        "sort": "name_asc", "tagsLimit": 1, "assignmentLimit": 1,
    }).json()
    assert [group["tag"] for group in groups["tags"]] == ["release"]
    assert groups["tags"][0]["hasMore"] is True
    assert groups["tags"][0]["assignments"][0]["buildId"] == second
    assert groups["nextCursor"]

    def deliver(template, build_id, memory):
        sbx = sandbox_context.add(Sandbox.create(
            template=template, timeout=300,
            request_timeout=SDK_REQUEST_TIMEOUT_SECONDS,
            headers={"x-request-id": sandbox_context.request_id},
        ))
        cr = get_sandbox_cr(sbx)
        # A cold-start delivery embeds the selected Version's workload.
        container = next(c for c in cr["spec"]["template"]["spec"]["containers"] if c["name"] == "business")
        assert container["image"] == TEMPLATE_IMAGE
        assert container["resources"]["requests"]["memory"] in memory
        assert not any(
            owner.get("kind") == "SandboxTemplate" and owner.get("name") == build_id
            for owner in cr["metadata"].get("ownerReferences", [])
        )
        assert sbx.commands.run("echo template-ok").stdout.strip() == "template-ok"
        return sbx

    # Test all three selectors against the actual runtime, keeping only one
    # delivered Sandbox alive at a time to avoid exhausting CI quota.
    for template, build_id, memory in (
        (name, second, {"768Mi"}),
        (f"{name}:stable", first, {"1Gi", "1024Mi"}),
    ):
        sbx = deliver(template, build_id, memory)
        sbx.kill()
        sandbox_context.sandboxes.remove(sbx)
    survivor = deliver(first, first, {"1Gi", "1024Mi"})
    api("DELETE", "/templates/tags", 204, json={"name": name, "tags": ["stable"]})
    eventually(
        lambda: api("GET", tag_exists, params={"tag": "stable"}).json(),
        lambda value: not value["exists"], "stable tag removed",
    )

    api("DELETE", f"/templates/{second}", 204)
    wait_deleted("sandboxtemplate", second)
    eventually(
        lambda: api("GET", f"/v2/templates/{name}").json(),
        lambda value: value["buildCount"] == 1 and value["defaultBuild"]["buildID"] == first,
        "default falls back to surviving Ready Build",
    )
    api("DELETE", f"/templates/{name}", 204)
    wait_deleted("sandboxtemplate", first)
    wait_missing(api, f"/templates/aliases/{name}")
    api("POST", "/sandboxes", 400, json={"templateID": name, "timeout": 60})
    # Deleting the source Version must not delete or interrupt delivery.
    assert survivor.commands.run("echo still-running").stdout.strip() == "still-running"


def build_condition(version):
    return next(
        (cond for cond in version.get("status", {}).get("conditions", [])
         if cond["type"] == "BuildReady"), {},
    )


def assert_version_owner(resource, version):
    owner = next(
        (ref for ref in resource["metadata"].get("ownerReferences", [])
         if ref.get("controller")), None,
    )
    assert owner is not None
    assert owner["kind"] == "SandboxTemplate"
    assert owner["name"] == version["metadata"]["name"]
    assert owner["uid"] == version["metadata"]["uid"]


def patch_checkpoint_result(checkpoint, phase, backend_id):
    # Simulate the missing provider only, never edit the Version or Sandbox.
    # The UID and RV tests prevent writing to a replaced or concurrently
    # updated Checkpoint. This is intentionally restricted to isolated E2E
    # environments without a real filesystem checkpoint provider.
    metadata = checkpoint["metadata"]
    assert checkpoint.get("status", {}).get("phase", "") in ("", "Pending")
    status = {
        "observedGeneration": metadata["generation"],
        "phase": phase,
    }
    if phase == "Succeeded":
        status["checkpointId"] = backend_id
    else:
        status["message"] = "simulated E2E provider failure"
    patch = [
        {"op": "test", "path": "/metadata/uid", "value": metadata["uid"]},
        {"op": "test", "path": "/metadata/resourceVersion", "value": metadata["resourceVersion"]},
        {"op": "add", "path": "/status", "value": status},
    ]
    subprocess.run(
        ["kubectl", "patch", "checkpoint", metadata["name"],
         "-n", metadata["namespace"], "--subresource=status", "--type=json",
         "-p", json.dumps(patch)],
        check=True, capture_output=True, text=True, timeout=30,
    )


@pytest.mark.skipif(
    os.environ.get("TEMPLATE_E2E_MOCK_CHECKPOINT") != "1",
    reason="requires a placeholder image, authenticated upload gateway and no checkpoint provider",
)
@pytest.mark.parametrize("capture_succeeds", [True, False], ids=["capture-success", "capture-failure"])
def test_template_execute_build_with_simulated_capture(template_api, sandbox_context, capture_succeeds):
    """Real upload/COPY/RUN; simulate only the final provider status."""
    name, api = template_api
    build_id = reserve(api, name, tags=("built",))
    sandbox_context.add_log_grep(build_id)
    checkpoint_name = f"{build_id}-checkpoint"
    version = resource_by_name("sandboxtemplate", build_id)
    assert version is not None

    # Wait for the actual Draft Sandbox and running Pod; a missing placeholder
    # configuration is a failure when this test is explicitly enabled.
    box = eventually(
        lambda: resource_by_name("sandbox", build_id),
        lambda value: value is not None and any(
            cond["type"] == "Ready" and cond["status"] == "True"
            for cond in value.get("status", {}).get("conditions", [])
        ),
        "Draft Build Sandbox Ready",
    )
    assert_version_owner(box, version)
    pod = eventually(
        lambda: resource_by_name("pod", build_id),
        lambda value: value is not None and any(
            cond["type"] == "Ready" and cond["status"] == "True"
            for cond in value.get("status", {}).get("conditions", [])
        ),
        "Draft Build Pod Ready",
    )
    assert any(
        ref.get("controller") and ref["uid"] == box["metadata"]["uid"]
        for ref in pod["metadata"].get("ownerReferences", [])
    )

    # The real upload probe initializes the Draft runtime and returns a
    # token-scoped gateway URL. Upload the raw tar.gz just as the SDK does.
    payload = b"community-template-e2e"
    archive = io.BytesIO()
    with tarfile.open(fileobj=archive, mode="w:gz") as tar:
        entry = tarfile.TarInfo("payload.txt")
        entry.size = len(payload)
        entry.mode = 0o644
        tar.addfile(entry, io.BytesIO(payload))
    data = archive.getvalue()
    files_hash = hashlib.sha256(data).hexdigest()
    upload = api("GET", f"/templates/{name}/files/{files_hash}", 201).json()
    assert upload["present"] is False
    assert upload["headers"]["X-Access-Token"]
    response = requests.put(
        upload["url"], headers=upload["headers"], data=data,
        timeout=SDK_REQUEST_TIMEOUT_SECONDS, allow_redirects=False,
    )
    assert 200 <= response.status_code < 300, f"build upload failed: {response.status_code}"

    api("POST", f"/v2/templates/{name}/builds/{build_id}", 202, json={
        "fromImage": TEMPLATE_IMAGE,
        "steps": [
            {"type": "COPY", "args": ["payload.txt", "/tmp/template-payload.txt"], "filesHash": files_hash},
            {"type": "RUN", "args": ["test \"$(cat /tmp/template-payload.txt)\" = community-template-e2e"]},
            {"type": "RUN", "args": ["printf 'run-completed' > /tmp/template-result.txt"]},
        ],
    })

    def read_capture():
        current = resource_by_name("sandboxtemplate", build_id)
        assert current is not None
        assert current.get("status", {}).get("phase") != "Failed", build_condition(current)
        return resource_by_name("checkpoint", checkpoint_name)

    checkpoint = eventually(read_capture, lambda value: value is not None, "capture Checkpoint created")
    current = resource_by_name("sandboxtemplate", build_id)
    assert current["status"]["phase"] == "Building"
    assert build_condition(current)["reason"] == "Provisioned"
    assert not current["status"].get("artifacts")
    assert_version_owner(checkpoint, version)
    assert checkpoint["spec"]["sandboxName"] == build_id
    assert checkpoint["spec"]["podName"] == build_id
    assert checkpoint["spec"]["containers"] == ["business"]
    assert checkpoint["spec"]["persistentContents"] == ["filesystem"]
    assert checkpoint["spec"]["keepRunning"] is True

    # Check the actual files in the submitted-image Pod before any fake
    # capture status is written. COPY and RUN cannot be bypassed by the test.
    current_box = resource_by_name("sandbox", build_id)
    current_pod = resource_by_name("pod", build_id)
    assert current_box["metadata"]["uid"] == box["metadata"]["uid"]
    assert current_pod["metadata"]["uid"] == pod["metadata"]["uid"]
    business = next(c for c in current_pod["spec"]["containers"] if c["name"] == "business")
    assert business["image"] == TEMPLATE_IMAGE
    result = subprocess.run(
        ["kubectl", "exec", "-n", pod["metadata"]["namespace"], build_id,
         "-c", "business", "--", "cat", "/tmp/template-result.txt"],
        check=True, capture_output=True, text=True, timeout=30,
    )
    assert result.stdout == "run-completed"
    assert build_status(api, name, build_id)["status"] == "building"

    backend_id = f"e2e-simulated-{build_id}"
    patch_checkpoint_result(checkpoint, "Succeeded" if capture_succeeds else "Failed", backend_id)

    if capture_succeeds:
        wait_ready(api, name, build_id)
        current = resource_by_name("sandboxtemplate", build_id)
        assert build_condition(current)["reason"] == "Captured"
        assert current["status"]["observedGeneration"] == current["metadata"]["generation"]
        assert current["status"]["artifacts"] == [
            {"type": "checkpoint", "name": checkpoint_name, "value": backend_id}
        ]
        assert_default(api, name, build_id)
        # The artifact is deliberately synthetic: never attempt restore from it.
        wait_deleted("sandbox", build_id)
        wait_deleted("pod", build_id)
        assert resource_by_name("checkpoint", checkpoint_name) is not None
    else:
        status = eventually(
            lambda: build_status(api, name, build_id),
            lambda value: value["status"] == "error",
            "provider failure published",
        )
        assert "simulated E2E provider failure" in status["reason"]["message"]
        current = resource_by_name("sandboxtemplate", build_id)
        assert build_condition(current)["reason"] == "CaptureFailed"
        assert not current["status"].get("artifacts")
        assert "defaultBuild" not in api("GET", f"/v2/templates/{name}").json()
        wait_deleted("sandbox", build_id)
        wait_deleted("pod", build_id)
        wait_deleted("checkpoint", checkpoint_name)

    api("DELETE", f"/templates/{name}", 204)
    wait_deleted("sandboxtemplate", build_id)
    wait_deleted("checkpoint", checkpoint_name)
    wait_missing(api, f"/templates/aliases/{name}")
