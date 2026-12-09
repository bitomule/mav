# mav network mock addon, embedded in the mav binary and written next to the
# run (see network_mock.go). mitmdump loads it with -s. It does two things:
#
#   * tells mav the proxy is listening, in a file it flushes at once: what
#     mitmdump prints to a file is buffered, so its own "started" line can
#     reach the disk only when it exits;
#   * writes one JSON line per request to mav_mock_events, saying whether it
#     was recorded, replayed from the HAR, or unmatched (no recording, so
#     mitmproxy answered server_replay_extra without going to the network),
#     and whether a connection to a real server was opened for it.
#
# mav reads that file to build network-mock.json, fail a strict replay that
# had unmatched requests, and fail any replay that reached a server.
import asyncio
import fnmatch
import json
import os
import time

from mitmproxy import ctx, http


def _parse_patterns(raw):
    if not raw:
        return []
    return [p.strip().lower() for p in raw.split(",") if p.strip()]


class MavNetworkMock:
    def __init__(self):
        self.events = None
        self.server_connects = 0
        self.dns_server_conns = set()
        self.served = {}
        self.hosts = []
        self.ignore_hosts = []

    def load(self, loader):
        loader.add_option("mav_mock_events", str, "", "File mav reads the mock's requests from (JSON lines).")
        loader.add_option("mav_mock_ready", str, "", "File written once the proxy listens.")
        loader.add_option("mav_mock_hosts", str, "", "Comma-separated host patterns to include in the mock.")
        loader.add_option("mav_mock_ignore_hosts", str, "", "Comma-separated host patterns to exclude from the mock.")
        loader.add_option("mav_mock_unmatched", int, 404, "HTTP status for ignored hosts in replay mode.")

    def configure(self, updated):
        if "mav_mock_events" in updated and ctx.options.mav_mock_events:
            self.events = open(ctx.options.mav_mock_events, "a", buffering=1)
        if "mav_mock_hosts" in updated:
            self.hosts = _parse_patterns(ctx.options.mav_mock_hosts)
        if "mav_mock_ignore_hosts" in updated:
            self.ignore_hosts = _parse_patterns(ctx.options.mav_mock_ignore_hosts)

    def _is_host_ignored(self, flow):
        if not self.hosts and not self.ignore_hosts:
            return False
        host = (flow.request.pretty_host or flow.request.host or "").strip().lower()
        if self.hosts and not any(fnmatch.fnmatchcase(host, pat) for pat in self.hosts):
            return True
        if self.ignore_hosts and any(fnmatch.fnmatchcase(host, pat) for pat in self.ignore_hosts):
            return True
        return False

    async def running(self):
        path = ctx.options.mav_mock_ready
        if not path:
            return
        servers = ctx.master.addons.get("proxyserver").servers
        # The proxyserver addon starts its servers in its own running hook,
        # which runs before this one; wait for them rather than trust that.
        for _ in range(600):
            if all(s.is_running for s in servers):
                break
            await asyncio.sleep(0.05)
        modes = [s.mode.full_spec for s in servers if s.is_running]
        with open(path + ".tmp", "w") as f:
            json.dump({"listening": modes, "pid": os.getpid()}, f)
        os.replace(path + ".tmp", path)

    def _write(self, record):
        if self.events is not None:
            self.events.write(json.dumps(record, separators=(",", ":")) + "\n")

    def dns_request(self, flow):
        # Local mode intercepts the app's DNS lookups too and resolves them
        # upstream; track their server connections so replay does not fail as
        # non-hermetic on name resolution (#182).
        if flow.server_conn is not None and getattr(flow.server_conn, "id", None):
            self.dns_server_conns.add(flow.server_conn.id)

    def _is_dns_connection(self, server):
        if getattr(server, "id", None) in self.dns_server_conns:
            return True
        address = server.address
        port = address[1] if address and len(address) >= 2 else None
        return port == 53

    def server_connected(self, data):
        if self._is_dns_connection(data.server):
            return
        self.server_connects += 1
        address = data.server.address
        addr = "%s:%s" % (address[0], address[1]) if address and len(address) >= 2 else ""
        self._write({"event": "server_connect", "address": addr, "ts": time.time()})

    def request(self, flow):
        if self._is_host_ignored(flow):
            flow.metadata["mav_mock"] = "ignored"
            if ctx.options.server_replay:
                # Hermetic replay: answer ignored hosts locally without
                # consulting the HAR or opening a server connection.
                status = ctx.options.mav_mock_unmatched or 404
                flow.response = http.Response.make(status, b"", {"X-Mav-Mock": "ignored"})
            return
        # Script addons run before mitmproxy's serverplayback in each hook,
        # so this reads whether the request has a recording before
        # serverplayback answers it. It has to be read from the recording:
        # serverplayback answers an unmatched request with
        # server_replay_extra and marks that a replay too.
        if not ctx.options.server_replay:
            return
        playback = ctx.master.addons.get("serverplayback")
        if playback is None:
            return
        key = playback._hash(flow)
        recorded = playback.flowmap.get(key)
        if recorded:
            # Ignore incomplete entries (status 0 from a request cancelled
            # during recording, e.g. in an older HAR) so serverplayback never
            # answers status 0 (#183).
            recorded = [
                f for f in recorded
                if f.response is not None and f.response.status_code > 0
            ]
            if recorded:
                playback.flowmap[key] = recorded
            else:
                playback.flowmap.pop(key, None)
        if not recorded:
            flow.metadata["mav_mock"] = "unmatched"
            return
        # With server_replay_reuse serverplayback keeps every recorded
        # response but always serves the first. Equal requests get them in
        # the recorded order instead, and the last one once they run out;
        # responseheaders swaps it in after serverplayback has answered.
        served = self.served.get(key, 0)
        self.served[key] = served + 1
        flow.metadata["mav_mock"] = "replayed"
        flow.metadata["mav_mock_response"] = recorded[min(served, len(recorded) - 1)].response

    def responseheaders(self, flow):
        source = flow.metadata.pop("mav_mock_response", None)
        if source is not None and flow.is_replay == "response":
            flow.response = source.copy()
            flow.is_replay = "response"

    def _flow_record(self, flow, error=""):
        response = flow.response
        status = response.status_code if response is not None else 0
        if flow.metadata.get("mav_mock") == "ignored":
            kind = "ignored"
        elif not ctx.options.server_replay:
            kind = "recorded" if status > 0 else "incomplete"
        else:
            kind = flow.metadata.get("mav_mock", "unmatched")
        reached = bool(flow.server_conn and flow.server_conn.timestamp_start)
        record = {
            "event": "request",
            "type": kind,
            "method": flow.request.method,
            "url": flow.request.pretty_url,
            "status": status,
            "reached_server": reached,
            "ts": time.time(),
        }
        if error:
            record["error"] = error
        return record

    def response(self, flow):
        self._write(self._flow_record(flow))

    def error(self, flow):
        if flow.response is None:
            self._write(self._flow_record(flow, error=str(flow.error) if flow.error else "error"))

    def done(self):
        if self.events is not None:
            self.events.close()
            self.events = None


addons = [MavNetworkMock()]
