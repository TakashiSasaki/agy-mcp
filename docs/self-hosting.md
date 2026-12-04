# Self-host agy-mcp on Linux

Choose how clients reach agy-mcp after the [shared build and local check](#build-and-check-the-local-server).

| Deployment | Connection | What runs on the host |
| --- | --- | --- |
| [ChatGPT through Secure MCP Tunnel](#connect-through-chatgpt-secure-mcp-tunnel) | Select the tunnel in ChatGPT. | `tunnel-client` launches agy-mcp over stdio. |
| [Standalone server under systemd](#run-a-standalone-http-server-with-systemd) | Point a Streamable HTTP MCP client at `http://127.0.0.1:8765/mcp`. | The `agy-mcp.service` user unit runs agy-mcp directly in HTTP mode. |

In either deployment, a separate supervisor runs Antigravity CLI (`agy`) for each job and saves its state on the host. Transports sharing the AGY profile use the same `AGY_MCP_STATE_DIR`.

## Cloud job sync

Both run tools require a registered cloud project and a live sync worker. The configuration requires AGY 1.5.4 or newer, Linux and the existing `antigravity-cli-daemon.service` systemd user unit. Set up and sign in to AGY, register the cloud project and start Remote Control before enabling new job admission. Tool discovery and existing job reads remain available while the worker is offline.

Check job execution, project registration and cloud sync after changing AGY versions. The managed updater stages new releases for an operator to apply.

Use one canonical local `AGY_MCP_STATE_DIR` per AGY profile. Set the same directory in the worker, the HTTP server and the tunnel child. The worker records this association in the profile's private `.agy-mcp-sync` directory. A separate job store needs a separate AGY profile. Keep the same installed executable for the worker and both transports.

Use the same managed AGY executable in `AGY_MCP_AGY_PATH` for the worker and both MCP transports, and in `ExecStart` for `antigravity-cli-daemon.service`. The running services use the write-protected snapshot at `~/.local/opt/agy/managed/current/agy`. Set `AGY_CLI_DISABLE_AUTO_UPDATE=true` in their environments so version changes are coordinated by the updater. Check the managed executable with `--version` before starting the services. [AGY updater settings](https://antigravity.google/docs/cli/troubleshooting/#resolve-self-updater-locks-and-failures)

Copy [the sync worker unit](../deploy/agy-mcp-sync.service) to the systemd user unit directory and adapt its AGY path, agy-mcp path and job store to the installation. To require an explicit restart on this host, install [the daemon drop-in](../deploy/agy-daemon-manual-restart.conf) under `antigravity-cli-daemon.service.d/`, install [the health check](../deploy/agy-remote-control-health.sh) as `~/.local/libexec/agy-remote-control-health`, and use [the watchdog drop-in](../deploy/agy-sync-watchdog.conf). The health check reports failures to the journal. Run `systemctl --user daemon-reload` and `systemctl --user enable --now agy-mcp-sync.service`. Bring up the MCP transports using the same binary.

The worker continues to record and confirm local job revisions after a client disconnects. To check the setup, submit a disposable job, verify that execution can finish with syncing pending, and explicitly run `agy-mcp sync-refresh` on the host or call `agy_restart_sync_daemon`. The refresh defers when a job or conversation is active. It returns an error before restarting if a local title is empty and a current snapshot conflicts with the staged binding. Check `daemon_restarted`, `confirmed_jobs` and `pending_jobs` and verify sync by the original job ID. Submissions may return `cloud_sync_busy` with `job_started: false` while the profile is locked. Retry the same request and key after maintenance.

If the configured AGY executable is older than the minimum, the worker refuses to start. The journal reports the detected and required versions, and the supplied systemd unit stops retrying on exit status 78 (`CONFIG`). Restore a supported executable across the services, reload any changed units and start the worker. Check a previously submitted job by its original ID; retry a refused submission with the same request and key.

### Automatic AGY updates on this host

Install `deploy/agy-auto-update.py` as `~/.local/libexec/agy-mcp-auto-update`, and install and enable `deploy/agy-auto-update.service` and `deploy/agy-auto-update.timer` as systemd user units. For an existing deployment, initialize `managed/current` as a symlink to the directory of the running write-protected AGY binary before changing the service paths; then coordinate the first rollout with the admission lock. For a fresh installation, create the first write-protected snapshot and `current` symlink before starting the sync worker. Configure the Remote Control daemon, worker, HTTP and tunnel services, and any local stdio client to use `managed/current/agy`.

The persistent timer runs `agy update` every 15 minutes and catches up after downtime. A new ordinary CLI build is copied to a content-addressed, write-protected release and exposed at `~/.local/opt/agy/managed/staged/agy`. To apply it, run `~/.local/libexec/agy-mcp-auto-update apply` in the systemd user's session. When idle, the cutover takes the admission lock, prepares pending conversation revisions, switches the sync worker and starts Remote Control on the same new release. The previous release is retained for recovery. Inspect `journalctl --user -u agy-auto-update.service` for staging results. Previously launched stdio servers using another agy-mcp executable or stale configuration must reconnect after an agy-mcp server upgrade.

When replacing the agy-mcp server build, stop intake and let execution finish. Keep the job store, sync receipts and profile maintenance record. Restore the previous binary and matching service configuration together during a rollback. Start the worker before reopening intake, and inspect any pending jobs by their original IDs. If an explicitly requested stop/start was interrupted, the worker recovers the service using the maintenance record.

## Prerequisites

- A Linux account with a systemd user session, Bash, Git, Go as specified in [go.mod](../go.mod), and `curl` and `jq` for the health checks. The local MCP check uses Python 3. Linux job cleanup requires a readable `/proc` and kernel support for subreapers and pidfds. See [Linux job cleanup](../README.md#linux-job-cleanup-and-systemd-tunnel-restarts).
- Antigravity CLI 1.1.15 or later, signed in under the account that will run the service. Install the CLI from [Antigravity](https://antigravity.google/) and launch `agy` interactively to sign in. For a headless host using Google Application Default Credentials, see the authentication note in [Requirements](../README.md#requirements).
- For the ChatGPT tunnel deployment, install `tunnel-client` on the same host. Get a binary for the host architecture from [OpenAI's tunnel-client releases](https://github.com/openai/tunnel-client/releases/latest) and put it on `PATH`. The commands below were checked with tunnel-client 0.0.18. The stdio tunnel uses outbound HTTPS to OpenAI and needs no public MCP listener. See the [Secure MCP Tunnel guide](https://developers.openai.com/api/docs/guides/secure-mcp-tunnels).

Use an account and workspace you trust with the host user's files. agy-mcp runs AGY with permission prompts disabled. An explicit job working directory selects the workspace, while the process retains the host user's filesystem permissions. See [execution boundaries](../README.md#agent-delegation-and-recovery).

## Build and check the local server

Run the shell blocks from the same Bash session so the path variables remain available. The clone command selects the branch used for this guide. Record the commit if you need to reproduce a deployment later.

```bash
git clone --branch codex/local-enhancements https://github.com/TakashiSasaki/agy-mcp.git
cd agy-mcp
git rev-parse HEAD

agy_bin="$HOME/.local/opt/agy/managed/current/agy"  # Managed snapshot of the current CLI.
agy_mcp_bin="$HOME/.local/bin/agy-mcp"
agy_state_dir="$HOME/.local/state/agy-mcp"
install -d -m 700 "$agy_state_dir"
mkdir -p "$HOME/.local/bin"
"$agy_bin" --version
go version
```

On a fresh install, build and stage the executable next to its final path so the move is atomic. If you already have a running installation at this path, use [Update and roll back](#update-and-roll-back).

```bash
(
  set -e
  test ! -e "$agy_mcp_bin"
  build_dir="$(mktemp -d "$HOME/.local/bin/.agy-mcp-build.XXXXXX")"
  trap 'rm -f -- "$build_dir/agy-mcp"; rmdir -- "$build_dir"' EXIT
  go build -trimpath -o "$build_dir/agy-mcp" .
  "$build_dir/agy-mcp" --version
  mv -- "$build_dir/agy-mcp" "$agy_mcp_bin"
)

export AGY_MCP_AGY_PATH="$agy_bin"
export AGY_CLI_DISABLE_AUTO_UPDATE=true
export AGY_MCP_STATE_DIR="$agy_state_dir"
"$agy_mcp_bin" doctor
```

Expect a fork version with `+local.<commit>` and a passing doctor check. If automatic Go selection cannot find a release for the language version in `go.mod`, install a released patch version satisfying it and set `GOTOOLCHAIN` to that version. See [source build details](../README.md#build-from-source-forks-and-local-branches) and [doctor checks](../README.md#preflight-agy-mcp-doctor).

Verify discovery and a read-only call over a fresh stdio connection. This check lists models to verify AGY sign-in and starts no agent turn.

```bash
timeout 30s python3 - "$agy_mcp_bin" <<'PY'
import json
import subprocess
import sys

with subprocess.Popen([sys.argv[1]], stdin=subprocess.PIPE, stdout=subprocess.PIPE, text=True) as server:
    def send(message):
        server.stdin.write(json.dumps({"jsonrpc": "2.0", **message}) + "\n")
        server.stdin.flush()

    def request(request_id, method, params):
        send({"id": request_id, "method": method, "params": params})
        for line in server.stdout:
            reply = json.loads(line)
            if reply.get("id") == request_id:
                if "error" in reply:
                    raise RuntimeError(reply["error"])
                return reply["result"]
        raise RuntimeError(f"MCP closed before replying to {method}")

    initialized = request(1, "initialize", {
        "protocolVersion": "2025-03-26", "capabilities": {},
        "clientInfo": {"name": "agy-mcp-setup-check", "version": "1"},
    })
    send({"method": "notifications/initialized"})
    names = []
    params = {}
    while True:
        page = request(2, "tools/list", params)
        names.extend(tool["name"] for tool in page["tools"])
        cursor = page.get("nextCursor")
        if not cursor:
            break
        params = {"cursor": cursor}
    assert "agy_info" in names and "agy_wait_any" in names
    response = request(3, "tools/call", {"name": "agy_info", "arguments": {"check_auth": True}})
    assert not response.get("isError"), response
    info = response["structuredContent"]
    assert info["runtime"]["auth_status"] == "ok", info["runtime"]
    assert info["server_version"] == initialized["serverInfo"]["version"]
    assert info["tool_count"] == len(names) == len(set(names))
    assert set(info["tool_names"]) == set(names)
    print(info["server_version"], len(names), info["catalog_sha256"])
PY
```

## Connect through ChatGPT Secure MCP Tunnel

### Set up a private tunnel

In [Platform tunnel settings](https://platform.openai.com/settings/organization/tunnels), create or select a tunnel and copy its ID. Associate it with the Platform organization and the ChatGPT workspace that will use it. Creating a tunnel requires Tunnels Read and Manage. The runtime credential and the person selecting the tunnel in ChatGPT need Tunnels Read and Use. ChatGPT workspace controls also have to allow custom MCP servers. Create a restricted runtime key in [Platform API keys](https://platform.openai.com/settings/organization/api-keys). Keep management credentials separate. [OpenAI permission and workspace guidance](https://developers.openai.com/api/docs/guides/secure-mcp-tunnels#permissions-and-access)

Create a named profile and give it a private file reference for the runtime key. The commands use a new `agy` profile. If that name is already in use, inspect the existing configuration before reusing or choosing a different name. Keep the instance name, profile argument, health path and drop-in directory consistent when renaming.

```bash
tunnel_client_bin="$(realpath "$(type -P tunnel-client)")"
profile_dir="$HOME/.config/tunnel-client"
runtime_dir="$HOME/.local/state/tunnel-client"
health_url_file="$runtime_dir/agy-health.url"
key_file="$profile_dir/secrets/agy-runtime.key"
install -d -m 700 "$profile_dir/secrets" "$runtime_dir"

(
  set -e
  umask 077
  set -o noclobber
  read -rsp 'Tunnel runtime key: ' runtime_key
  printf '\n'
  test -n "$runtime_key"
  printf '%s\n' "$runtime_key" > "$key_file"
  unset runtime_key

  read -rp 'Tunnel ID: ' tunnel_id
  "$tunnel_client_bin" init --sample sample_mcp_stdio_local \
    --profile-dir "$profile_dir" --profile agy --tunnel-id "$tunnel_id" \
    --control-plane-api-key-ref "file:$key_file" \
    --mcp-command "\"$agy_mcp_bin\"" --health-listen-addr 127.0.0.1:0
  "$tunnel_client_bin" doctor --profile-dir "$profile_dir" --profile agy --explain
)
```

### Start the tunnel client

For an interactive setup, keep this command running in the terminal that has the build step's exported AGY settings. Use another terminal for the health check below, setting `health_url_file` to the same path.

```bash
"$tunnel_client_bin" run --profile-dir "$profile_dir" --profile agy \
  --health.url-file "$health_url_file"
```

For a background service, use the next section. Stop the foreground client before switching to systemd.

### Optional tunnel user service

For a new host, install the following instance unit and its [job lifecycle drop-in](../deploy/agy-tunnel-job-lifecycle.conf). If you already manage the `agy` profile with systemd, compare these settings with `systemctl --user cat tunnel-client@agy.service` and adapt that service. Run one tunnel client per tunnel ID.

```bash
(
  set -e
  set -o noclobber
  unit_dir="$HOME/.config/systemd/user"
  unit_path="$unit_dir/tunnel-client@agy.service"
  mkdir -p "$unit_dir"
  cat > "$unit_path" <<UNIT
[Unit]
Description=Secure MCP Tunnel for agy-mcp

[Service]
Type=simple
WorkingDirectory=%h
Environment="AGY_MCP_AGY_PATH=$agy_bin"
Environment="AGY_CLI_DISABLE_AUTO_UPDATE=true"
Environment="AGY_MCP_STATE_DIR=$agy_state_dir"
ExecStart="$tunnel_client_bin" run --profile-dir "$profile_dir" --profile agy --health.url-file "$health_url_file"
Restart=on-failure
RestartSec=5s

[Install]
WantedBy=default.target
UNIT

  install -D -m 644 deploy/agy-tunnel-job-lifecycle.conf \
    "$unit_dir/tunnel-client@agy.service.d/20-job-lifecycle.conf"
  systemctl --user daemon-reload
  systemctl --user enable --now tunnel-client@agy.service
  systemctl --user show tunnel-client@agy.service -p MainPID -p KillMode
)
```

For ADC, add `AGY_ADC_AUTH=1` and the required credential environment to the service. If jobs use tools installed outside the service's `PATH`, include their directories in the unit's environment. Reload and restart the service after editing it.

The instance-specific `KillMode=process` lets active job supervisors outlive the tunnel. Use `agy_cancel` when the job itself needs to stop. For startup at boot without an interactive login, check the account's linger setting with `loginctl show-user "$USER" -p Linger` and use your host's user-service policy.

### Verify the tunnel

```bash
"$tunnel_client_bin" health --url-file "$health_url_file" --require-control-plane-poll
```

If the first poll is still pending, check again when it completes. Use `journalctl --user -u tunnel-client@agy.service -n 50` for startup errors. For a healthy client, confirm readiness and a successful control-plane poll before connecting ChatGPT.

### Connect ChatGPT

In [ChatGPT Plugins](https://chatgpt.com/#settings/Connectors), add a custom MCP server, choose **Tunnel** under Connection, and select the tunnel or enter its ID. Use **No authentication** for this private stdio server when no app-level authentication layer has been added. OpenAI still enforces tunnel and workspace access, and AGY uses its separate sign-in on the host. Create and install the plugin, then select it in a new conversation and call `agy_info`. Compare `server_version` with the installed binary and check that the expected tools are available. [OpenAI's ChatGPT connection steps](https://developers.openai.com/api/docs/guides/secure-mcp-tunnels#connect-from-chatgpt)

## Run a standalone HTTP server with systemd

After building and checking the binary, create a user service that runs agy-mcp directly. This path uses the server's Streamable HTTP transport. Install OpenSSL to generate the HTTP bearer token. Keep the service bound to loopback and give the token only to clients allowed to run jobs. If this transport shares the tunnel profile, use the same `agy_state_dir` as the tunnel and sync worker.

```bash
http_env_file="$HOME/.config/agy-mcp/http.env"
unit_dir="$HOME/.config/systemd/user"
unit_path="$unit_dir/agy-mcp.service"
(
  set -e
  set -o noclobber
  umask 077
  install -d -m 700 "$HOME/.config/agy-mcp"
  mkdir -p "$unit_dir"

  http_token="$(openssl rand -hex 32)"
  printf 'AGY_MCP_HTTP_TOKEN=%s\n' "$http_token" > "$http_env_file"
  unset http_token

  cat > "$unit_path" <<UNIT
[Unit]
Description=agy-mcp Streamable HTTP server

[Service]
Type=simple
WorkingDirectory=%h
Environment="AGY_MCP_AGY_PATH=$agy_bin"
Environment="AGY_CLI_DISABLE_AUTO_UPDATE=true"
Environment="AGY_MCP_STATE_DIR=$agy_state_dir"
EnvironmentFile=%h/.config/agy-mcp/http.env
ExecStart="$agy_mcp_bin" -http 127.0.0.1:8765
Restart=on-failure
RestartSec=5s

[Install]
WantedBy=default.target
UNIT

  systemctl --user daemon-reload
  systemctl --user enable --now agy-mcp.service
  systemctl --user status agy-mcp.service --no-pager
)
```

This unit uses systemd's default cgroup shutdown policy. Finish or explicitly cancel active jobs before stopping or restarting the service. Use `journalctl --user -u agy-mcp.service -n 50` for startup diagnostics. For startup at boot without an interactive login, check `loginctl show-user "$USER" -p Linger` and use your host's user-service policy.

Check that an authenticated MCP initialization returns `serverInfo`. The token comes from the private environment file through curl's standard input.

```bash
{
  printf 'Authorization: Bearer '
  sed -n 's/^AGY_MCP_HTTP_TOKEN=//p' "$http_env_file"
} | curl -fsS --max-time 10 --header @- \
  --header 'Content-Type: application/json' \
  --header 'Accept: application/json, text/event-stream' \
  --data '{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26","capabilities":{},"clientInfo":{"name":"agy-mcp-http-check","version":"1"}}}' \
  http://127.0.0.1:8765/mcp
```

Configure a Streamable HTTP MCP client on the host with `http://127.0.0.1:8765/mcp` and the bearer token from the environment file. Call `agy_info` and compare its version with the installed binary. For a client on another machine, you can forward the loopback port over SSH, for example with `ssh -N -L 8765:127.0.0.1:8765 user@host`, then use the same client URL. See [HTTP mode](../README.md#http-mode).

## Run a small job

From ChatGPT or the standalone HTTP client, create an empty test directory on the host, for example `mkdir -p "$HOME/agy-mcp-smoke"`. Use its absolute path as `cwd`. Choose a registered cloud project with `agy_list_projects(sync_filter: "cloud_only")`. Call `agy_run` with the following inputs, replacing the project ID and path and choosing a fresh idempotency key for this run. This step spends AGY model quota.

```json
{
  "prompt": "Reply with AGY MCP smoke check. Do not edit files.",
  "project": "your-registered-cloud-project-id",
  "cwd": "/home/your-user/agy-mcp-smoke",
  "timeout": "2m",
  "task_label": "setup-smoke",
  "idempotency_key": "setup-smoke-your-unique-key"
}
```

Save the exact arguments and returned `job_id`. Use `agy_wait` with `wait: "30s"` and `include_result: false`, then `agy_get_result` with `max_bytes: 4096`. Check for `state: "done"`, `partial: false` and the expected answer. Follow `next_cursor` until `complete: true` if the result spans pages. If a wait returns `running`, wait on the same ID. To continue a finished conversation, pass its `conversation_id`, the intended `cwd`, and a new key to `agy_run`. [Result paging and state semantics](../README.md#result-pages)

### Verify multi-job waiting

Run the smoke job twice with distinct idempotency keys and retain both job IDs. Once at least one has finished, call `agy_wait_any` with the two IDs, `wait: "1s"`, and `include_result: false`. Check that `job_id` belongs to the input set and appears in `ready_job_ids`. You can also use two retained completed jobs to exercise the tool without spending model quota. Use `wait_for_cloud: true` when readiness requires the cloud sync phase to settle.

## Update and roll back

Before the update, save the running `server_version` and a finished job ID for comparison. Check out the intended commit, record `git rev-parse HEAD`, and run the [repository checks](../AGENTS.md#build-test-lint).

Pause new tool calls and wait for active requests to finish. For the tunnel, inspect the dispatcher with the health command below. In either mode, inspect live jobs with `agy_info` or `agy_list_jobs`. Drain the standalone service's jobs before restarting it. For a tunnel service using the lifecycle drop-in, record the PID and start time of any job supervisor that must continue through the restart. A host reboot ends those processes.

Stop the MCP transports before replacing the executable. For systemd-managed transports, stop the corresponding user units. Stop the foreground client or disconnect local stdio clients when those transports share the profile.

```bash
(
  set -e
  stage="$(mktemp -d "$HOME/.local/bin/.agy-mcp-update.XXXXXX")"
  go build -trimpath -o "$stage/agy-mcp" .
  "$stage/agy-mcp" --version
  cp -p -- "$agy_mcp_bin" "$stage/previous"
  mv -- "$stage/previous" "$agy_mcp_bin.previous"
  mv -- "$stage/agy-mcp" "$agy_mcp_bin"
  rmdir -- "$stage"
)
```

Restart `agy-mcp-sync.service` and wait for its ready message in the journal before reopening intake. Start the MCP transports again (`tunnel-client@agy.service`, `agy-mcp-http.service` / `agy-mcp.service`, and any foreground or local stdio MCP clients) so every process sharing the AGY profile uses the same installed executable. An MCP process on a different executable inode returns `cloud_sync_unavailable` on job admission. Verify the new PIDs with `systemctl --user show` and confirm zero running `agy-mcp` processes reference a `(deleted)` executable (for example via `readlink /proc/<pid>/exe`). For a foreground tunnel, run its foreground command again. For either tunnel launch method, check for one tunnel owner with `pgrep -a -x tunnel-client` and wait for a successful poll. Through the client for your deployment, call `agy_info` and retrieve the saved job with `agy_get_result`. Keep the state directory and service configuration in place to preserve existing job IDs and keys.

To roll back, pause new calls, wait for dispatches and jobs to finish, stop the MCP transports, move `"$agy_mcp_bin.previous"` into `"$agy_mcp_bin"` with `mv`, and start the sync worker and transports in the same order. Repeat the version and result checks. After changing tool schemas, open the existing ChatGPT app, select **Refresh**, and test a changed tool in a new conversation. [Metadata refresh procedure](https://developers.openai.com/plugins/deploy/connect-chatgpt#refresh-metadata)

### Compare lookup latency across builds

Build both revisions and start a fresh MCP connection to each under the same account with the same project registry and conversation database. Call `agy_list_projects` with the same selective `query` and `agy_list_conversations` with the same small `limit`. Compare the structured results while the inputs are stable, and measure the time for each tool call. In service journals, use `elapsed_ms` on completed `mcp_request` records to measure handler time separately from client and tunnel time. Project searches can match a Git remote URL, so include a URL query when checking result equivalence. For a broad list of project IDs, call `agy_list_projects` with `compact: true`. Compare that call across builds with the same `limit`. Compact summaries preserve remote URLs and default branches while skipping worktree change checks. A full listing still inspects the worktrees it returns.

## Troubleshoot and recover

For tunnel diagnostics, inspect health and the tunnel unit. For standalone HTTP, check the `agy-mcp.service` journal and repeat the HTTP initialization above.

```bash
health_url="$(cat "$health_url_file")"
curl -fsS "$health_url/health?details=true" | jq '.components'
journalctl --user -u tunnel-client@agy.service -n 50
```

| Symptom | Check |
| --- | --- |
| AGY is unavailable or sign-in fails | Run `agy-mcp doctor` as the service user with its `AGY_MCP_AGY_PATH` and state path. Check the CLI version and auth in that environment. |
| Tunnel is absent from ChatGPT | Check the workspace association, the caller's tunnel permissions and the workspace's custom MCP policy. |
| Local MCP responds but a cloud call times out | Check tunnel readiness, last successful poll, then tool dispatch and response delivery. Discovery and successful polling can occur before an actual tool call reaches the server. Record the error and time, then make a bounded read-only check with `agy_info`. |
| The response to a job start was lost | Search using `agy_list_jobs` with the saved `idempotency_key`. Inspect the returned job ID with `agy_status`. If creation is still uncertain, replay the exact request with the same key. The binding lasts only while the original job remains in the same state store. |
| The process finished but output is incomplete | Inspect `state`, `failure_reason` and `partial` separately. Use `agy_events` to inspect the process outcome and `agy_get_result` to recover saved text. A failed job can carry an answer. |
| The reported version or tool list is stale | Compare `agy_info.server_version` and `catalog_sha256` with the deployed build and expected catalog. On Linux, `runtime.executable_state: "replaced"` identifies a running process using the old executable. Reconnect it and refresh app metadata after schema changes. |

The default job store is `$XDG_STATE_HOME/agy-mcp` or `~/.local/state/agy-mcp`. A stable absolute `AGY_MCP_STATE_DIR` keeps different launches on the same store. Completed jobs become eligible for cleanup after 24 hours by default. Export results you need beyond that window and protect the store, which contains job input and output. [Retention and recovery contract](../README.md#result-pages)
