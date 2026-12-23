#!/usr/bin/env python3
"""moustique-mon: watch that an HTTP and an MQTT subscription get the same messages.

Publishes a numbered message to a topic every --interval seconds (over HTTP),
subscribes to the same topic once over HTTP (PICKUP polling) and once over
MQTT, and logs every message one of the two subscriptions missed, together
with MQTT connects/drops/reconnects and HTTP errors. Meant to run for days on
a phone to see whether MQTT survives leaving home, losing mobile data, sleep.

Standard library only (own minimal MQTT 3.1.1 client), so it runs on Sailfish
without pip.

    moustique-mon.py run       # monitor (default)
    moustique-mon.py status    # summary of the running/last run
    moustique-mon.py publish   # publisher only (e.g. on a server, to also
                               # test delivery of messages sent while offline)

Reporting (besides the local log): events are published over HTTP to
/mushroom/logs/<log_name>/<LEVEL> (picked up by SceneryGo's LOGGER):
NOTICE for missed messages and MQTT drops, INFO for start, reconnects and a
daily summary. Events that can't be sent (offline) are queued and sent later.
The current counters are stored with PUTVAL at /mushroom/status/<log_name>.

Config: ~/.config/moustique-mon.conf (JSON, chmod 600), e.g.
    {"host": "cloud.moustique.xyz", "http_port": 33335, "mqtt_port": 8883,
     "tls": true, "username": "...", "password": "...",
     "topic": "/monitor/jolla"}
"""

import argparse
import base64
import codecs
import json
import os
import random
import socket
import ssl
import struct
import sys
import threading
import time
import urllib.parse
import urllib.request

CONF_PATH = os.path.expanduser("~/.config/moustique-mon.conf")
DATA_DIR = os.path.expanduser("~/.local/share/moustique-mon")
LOG_PATH = os.path.join(DATA_DIR, "mon.log")
STATE_PATH = os.path.join(DATA_DIR, "state.json")

DEFAULTS = {
    "host": "cloud.moustique.xyz",
    "http_port": 33335,
    "mqtt_port": 8883,
    "tls": True,
    "topic": "/monitor/jolla",
    "interval": 30,        # seconds between published messages
    "pickup_every": 5,     # seconds between HTTP PICKUPs
    "keepalive": 60,       # MQTT keepalive
    "grace": 120,          # seconds to wait for a message before calling it missed
    "clean_session": False,
    "log_name": "mqtttest",   # -> /mushroom/logs/mqtttest/<LEVEL>
    "summary_hour": 8,        # daily INFO summary at this local hour (-1 = off)
}

_log_lock = threading.Lock()
_remote = None  # Reporter, set by Monitor


def log(msg, level=None):
    """Log locally; with a level also report to /mushroom/logs/<log_name>/<level>."""
    line = "%s %s" % (time.strftime("%Y-%m-%d %H:%M:%S"), msg)
    with _log_lock:
        print(line, flush=True)
        try:
            with open(LOG_PATH, "a") as f:
                f.write(line + "\n")
        except OSError:
            pass
    if level and _remote:
        _remote.add(level, msg)


def rot13(s):
    return codecs.encode(s, "rot13")


def enc(s):
    return base64.b64encode(rot13(str(s)).encode()).decode()


def dec(s):
    return rot13(base64.b64decode(s).decode("utf-8", "replace"))


# ---------------------------------------------------------------- HTTP side

class Http:
    def __init__(self, cfg):
        scheme = "https" if cfg["tls"] else "http"
        self.base = "%s://%s:%d" % (scheme, cfg["host"], cfg["http_port"])
        self.cfg = cfg
        self.ctx = ssl.create_default_context() if cfg["tls"] else None

    def call(self, endpoint, **params):
        params["username"] = self.cfg["username"]
        params["password"] = self.cfg["password"]
        data = urllib.parse.urlencode({k: enc(v) for k, v in params.items()}).encode()
        req = urllib.request.Request(self.base + "/" + endpoint, data=data)
        with urllib.request.urlopen(req, timeout=20, context=self.ctx) as r:
            body = r.read().decode().strip()
        if not body:
            return None
        try:
            return json.loads(dec(body))
        except ValueError:
            return body


class Reporter(threading.Thread):
    """Sends log events over HTTP, keeping them while the network is down."""

    def __init__(self, http, cfg, tag):
        super().__init__(daemon=True)
        self.http, self.cfg, self.tag = http, cfg, tag
        self.queue, self.cond = [], threading.Condition()

    def add(self, level, msg):
        with self.cond:
            if len(self.queue) < 500:
                self.queue.append((level, "[%s %s] %s" % (self.tag, time.strftime("%H:%M:%S"), msg)))
            self.cond.notify()

    def run(self):
        while True:
            with self.cond:
                while not self.queue:
                    self.cond.wait()
                level, msg = self.queue[0]
            try:
                self.http.call("POST", topic="/mushroom/logs/%s/%s" % (self.cfg["log_name"], level),
                               message=msg, **{"from": "moustique-mon-" + self.tag})
                with self.cond:
                    self.queue.pop(0)
            except Exception:  # noqa: BLE001 - offline, retry later
                time.sleep(30)


# ---------------------------------------------------------------- MQTT side

def _mqtt_str(s):
    b = s.encode()
    return struct.pack("!H", len(b)) + b


def _remaining(n):
    out = bytearray()
    while True:
        d, n = n % 128, n // 128
        out.append(d | (0x80 if n else 0))
        if not n:
            return bytes(out)


class MqttSub(threading.Thread):
    """Minimal MQTT 3.1.1 subscriber with keepalive and reconnect."""

    def __init__(self, cfg, client_id, on_message, stats):
        super().__init__(daemon=True)
        self.cfg, self.client_id, self.on_message, self.stats = cfg, client_id, on_message, stats
        self.sock = None
        self.connected = False
        self.subscribed = threading.Event()

    def _send(self, data):
        self.sock.sendall(data)

    def _read_exact(self, n):
        buf = b""
        while len(buf) < n:
            chunk = self.sock.recv(n - len(buf))
            if not chunk:
                raise ConnectionError("connection closed by peer")
            buf += chunk
        return buf

    def _read_packet(self):
        first = self._read_exact(1)[0]
        mult, length = 1, 0
        while True:
            d = self._read_exact(1)[0]
            length += (d & 0x7F) * mult
            if not d & 0x80:
                break
            mult *= 128
        return first, self._read_exact(length) if length else b""

    def _connect(self):
        cfg = self.cfg
        raw = socket.create_connection((cfg["host"], cfg["mqtt_port"]), timeout=20)
        if cfg["tls"]:
            raw = ssl.create_default_context().wrap_socket(raw, server_hostname=cfg["host"])
        self.sock = raw
        flags = 0xC0 | (0x02 if cfg["clean_session"] else 0)
        var = _mqtt_str("MQTT") + bytes([4, flags]) + struct.pack("!H", cfg["keepalive"])
        payload = _mqtt_str(self.client_id) + _mqtt_str(cfg["username"]) + _mqtt_str(cfg["password"])
        body = var + payload
        self._send(bytes([0x10]) + _remaining(len(body)) + body)
        ptype, data = self._read_packet()
        if ptype >> 4 != 2 or len(data) < 2 or data[1] != 0:
            raise ConnectionError("CONNACK refused (%s)" % (data[1] if len(data) > 1 else "?"))
        session_present = bool(data[0] & 1)
        body = struct.pack("!H", 1) + _mqtt_str(cfg["topic"]) + bytes([1])
        self._send(bytes([0x82]) + _remaining(len(body)) + body)
        return session_present

    def run(self):
        backoff = 2
        while True:
            try:
                t0 = time.time()
                sp = self._connect()
                self.connected = True
                self.stats["mqtt_connects"] += 1
                if self.stats["mqtt_connects"] == 1:
                    log("MQTT ansluten (session_present=%s, %.1fs)" % (sp, time.time() - t0))
                else:
                    log("MQTT återansluten efter %.0fs (session_present=%s)" % (
                        time.time() - getattr(self, "dropped_at", t0), sp), "INFO")
                backoff = 2
                self._loop()
            except Exception as e:  # noqa: BLE001 - any failure means reconnect
                if self.connected:
                    self.stats["mqtt_drops"] += 1
                    self.dropped_at = time.time()
                    log("MQTT tappad: %s" % e, "NOTICE")
                else:
                    self.stats["mqtt_connect_failures"] += 1
                    if self.stats["mqtt_connect_failures"] <= 3 or backoff >= 60:
                        log("MQTT anslutning misslyckades: %s" % e)
            self.connected = False
            try:
                if self.sock:
                    self.sock.close()
            except OSError:
                pass
            time.sleep(backoff + random.random())
            backoff = min(backoff * 2, 60)

    def _loop(self):
        ka = self.cfg["keepalive"]
        self.sock.settimeout(1.0)
        last_rx = last_tx = time.time()
        ping_sent = None
        while True:
            now = time.time()
            if ping_sent and now - ping_sent > 30:
                raise ConnectionError("inget PINGRESP på 30s (halvöppen anslutning)")
            if not ping_sent and now - max(last_tx, last_rx) > ka / 2:
                self._send(b"\xc0\x00")
                ping_sent = last_tx = now
            try:
                first, data = self._read_packet()
            except socket.timeout:
                continue
            last_rx = time.time()
            ptype = first >> 4
            if ptype == 13:  # PINGRESP
                ping_sent = None
            elif ptype == 9:  # SUBACK
                self.subscribed.set()
            elif ptype == 3:  # PUBLISH
                qos = (first >> 1) & 3
                tlen = struct.unpack("!H", data[:2])[0]
                topic = data[2:2 + tlen].decode("utf-8", "replace")
                pos = 2 + tlen
                if qos:
                    pid = data[pos:pos + 2]
                    pos += 2
                    self._send(b"\x40\x02" + pid)
                self.on_message("mqtt", topic, data[pos:].decode("utf-8", "replace"))


# ---------------------------------------------------------------- monitor

class Monitor:
    def __init__(self, cfg, publish=True, subscribe=True):
        self.cfg = cfg
        self.http = Http(cfg)
        self.host_tag = socket.gethostname().split(".")[0]
        self.run_id = "%s-%04x" % (self.host_tag, random.getrandbits(16))
        self.publish_enabled, self.subscribe_enabled = publish, subscribe
        self.lock = threading.Lock()
        self.seen = {}      # key -> {"http": t, "mqtt": t, "first": t}
        self.stats = {
            "started": time.time(), "published": 0, "publish_failures": 0,
            "http_received": 0, "mqtt_received": 0, "http_errors": 0,
            "missed_by_mqtt": 0, "missed_by_http": 0, "duplicates": 0,
            "mqtt_connects": 0, "mqtt_drops": 0, "mqtt_connect_failures": 0,
            "http_resubscribes": 0, "last_missed": "",
        }
        self.mqtt = None
        self.http_ready = threading.Event()
        global _remote
        _remote = Reporter(self.http, cfg, self.host_tag)

    def on_message(self, via, topic, payload):
        if topic != self.cfg["topic"]:
            return
        try:
            m = json.loads(payload)
            key = "%s#%d" % (m["src"], m["seq"])
            sent = m.get("t")
        except (ValueError, KeyError, TypeError):
            return
        now = time.time()
        if isinstance(sent, (int, float)) and sent < self.stats["started"]:
            return  # backlog from before this run (persistent MQTT session); HTTP never subscribed to it
        with self.lock:
            self.stats[via + "_received"] += 1
            e = self.seen.setdefault(key, {"first": now, "sent": sent})
            if via in e:
                self.stats["duplicates"] += 1
                log("Dubblett via %s: %s" % (via.upper(), key), "NOTICE")
            e[via] = now

    def publisher(self):
        if self.subscribe_enabled:
            # Don't count messages sent before both subscriptions exist as missed.
            self.http_ready.wait(60)
            self.mqtt.subscribed.wait(60)
        seq = 0
        while True:
            seq += 1
            msg = json.dumps({"src": self.run_id, "seq": seq, "t": round(time.time(), 1)})
            try:
                self.http.call("POST", topic=self.cfg["topic"], message=msg, **{"from": self.run_id})
                self.stats["published"] += 1
            except Exception as e:  # noqa: BLE001
                self.stats["publish_failures"] += 1
                if self.stats["publish_failures"] % 10 == 1:
                    log("Publicering misslyckades (#%d): %s" % (seq, e))
            time.sleep(self.cfg["interval"])

    def http_subscriber(self):
        client = "%s-http" % self.run_id
        subscribed, failing_since = False, None
        while True:
            try:
                if not subscribed:
                    self.http.call("SUBSCRIBE", topic=self.cfg["topic"], client=client)
                    subscribed = True
                    self.stats["http_resubscribes"] += 1
                    self.http_ready.set()
                res = self.http.call("PICKUP", client=client)
                if failing_since:
                    down = time.time() - failing_since
                    log("HTTP tillbaka efter %.0fs" % down, "INFO" if down > 120 else None)
                    failing_since = None
                if isinstance(res, dict):
                    if "/server/action/resubscribe" in res:
                        subscribed = False
                    for topic, msgs in res.items():
                        for m in msgs if isinstance(msgs, list) else []:
                            self.on_message("http", m.get("topic", topic), m.get("message", ""))
            except Exception as e:  # noqa: BLE001
                self.stats["http_errors"] += 1
                if not failing_since:
                    failing_since = time.time()
                    log("HTTP-fel: %s" % e)
                # After an outage the server may have kicked us (5 min without PICKUP).
                if time.time() - failing_since > 60:
                    subscribed = False
            time.sleep(self.cfg["pickup_every"])

    def checker(self):
        while True:
            time.sleep(10)
            now = time.time()
            with self.lock:
                for key, e in list(self.seen.items()):
                    if now - e["first"] < self.cfg["grace"]:
                        continue
                    has_h, has_m = "http" in e, "mqtt" in e
                    if has_h and not has_m:
                        self.stats["missed_by_mqtt"] += 1
                        self.stats["last_missed"] = "MQTT %s %s" % (key, time.strftime("%H:%M:%S"))
                        log("MQTT MISSADE %s (HTTP fick det, MQTT %s)" %
                            (key, "ansluten" if self.mqtt and self.mqtt.connected else "frånkopplad"), "NOTICE")
                    elif has_m and not has_h:
                        self.stats["missed_by_http"] += 1
                        self.stats["last_missed"] = "HTTP %s %s" % (key, time.strftime("%H:%M:%S"))
                        log("HTTP MISSADE %s (MQTT fick det)" % key, "NOTICE")
                    del self.seen[key]
                st = dict(self.stats)
            st["mqtt_connected"] = bool(self.mqtt and self.mqtt.connected)
            st["updated"] = now
            st["topic"] = self.cfg["topic"]
            try:
                with open(STATE_PATH + ".tmp", "w") as f:
                    json.dump(st, f)
                os.replace(STATE_PATH + ".tmp", STATE_PATH)
            except OSError:
                pass
            self.periodic(st, now)

    def periodic(self, st, now):
        if now - getattr(self, "last_putval", 0) >= 300:
            self.last_putval = now
            try:
                self.http.call("PUTVAL", valname="/mushroom/status/%s" % self.cfg["log_name"],
                               val=json.dumps(st), **{"from": "moustique-mon-" + self.host_tag})
            except Exception:  # noqa: BLE001
                pass
        hour = self.cfg["summary_hour"]
        day = time.strftime("%Y-%m-%d")
        if hour >= 0 and time.localtime(now).tm_hour == hour and getattr(self, "summary_day", None) != day:
            self.summary_day = day
            log("Dygnssammanfattning: publicerat %d, mottaget HTTP %d / MQTT %d, missat MQTT %d / HTTP %d, "
                "MQTT-tapp %d, dubbletter %d, MQTT %s" % (
                    st["published"], st["http_received"], st["mqtt_received"], st["missed_by_mqtt"],
                    st["missed_by_http"], st["mqtt_drops"], st["duplicates"],
                    "ansluten" if st["mqtt_connected"] else "FRÅNKOPPLAD"), "INFO")

    def run(self):
        _remote.start()
        log("Startar %s: topic %s, %s:%d (HTTP) / %d (MQTT), TLS=%s, clean_session=%s" % (
            self.run_id, self.cfg["topic"], self.cfg["host"], self.cfg["http_port"],
            self.cfg["mqtt_port"], self.cfg["tls"], self.cfg["clean_session"]), "INFO")
        threads = []
        if self.subscribe_enabled:
            self.mqtt = MqttSub(self.cfg, "mon-%s-mqtt" % self.host_tag, self.on_message, self.stats)
            threads += [self.mqtt, threading.Thread(target=self.http_subscriber, daemon=True),
                        threading.Thread(target=self.checker, daemon=True)]
        if self.publish_enabled:
            threads.append(threading.Thread(target=self.publisher, daemon=True))
        for t in threads:
            t.start()
        try:
            while True:
                time.sleep(3600)
        except KeyboardInterrupt:
            pass


def status():
    try:
        with open(STATE_PATH) as f:
            st = json.load(f)
    except (OSError, ValueError):
        print("Ingen status än (%s)" % STATE_PATH)
        return 1
    age = time.time() - st["updated"]
    up = (st["updated"] - st["started"]) / 3600
    print("Topic %s, körtid %.1f h, status uppdaterad för %.0fs sedan%s" % (
        st["topic"], up, age, " (KÖR INTE?)" if age > 60 else ""))
    print("MQTT: %s, anslutningar %d, tapp %d, misslyckade försök %d" % (
        "ansluten" if st["mqtt_connected"] else "FRÅNKOPPLAD", st["mqtt_connects"],
        st["mqtt_drops"], st["mqtt_connect_failures"]))
    print("Publicerat %d (misslyckade %d). Mottaget HTTP %d, MQTT %d" % (
        st["published"], st["publish_failures"], st["http_received"], st["mqtt_received"]))
    print("Missade: MQTT %d, HTTP %d, dubbletter %d. HTTP-fel %d, HTTP-omprenumerationer %d" % (
        st["missed_by_mqtt"], st["missed_by_http"], st["duplicates"], st["http_errors"],
        st["http_resubscribes"]))
    if st["last_missed"]:
        print("Senast missat: %s" % st["last_missed"])
    print("Logg: %s" % LOG_PATH)
    return 0


def main():
    ap = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    ap.add_argument("mode", nargs="?", default="run", choices=["run", "status", "publish"])
    ap.add_argument("--config", default=CONF_PATH)
    ap.add_argument("--no-publish", action="store_true", help="only subscribe (someone else publishes)")
    args = ap.parse_args()

    os.makedirs(DATA_DIR, exist_ok=True)
    if args.mode == "status":
        return status()
    cfg = dict(DEFAULTS)
    try:
        with open(args.config) as f:
            cfg.update(json.load(f))
    except (OSError, ValueError) as e:
        print("Kan inte läsa %s: %s" % (args.config, e), file=sys.stderr)
        return 2
    if not cfg.get("username") or not cfg.get("password"):
        print("username/password saknas i %s" % args.config, file=sys.stderr)
        return 2
    Monitor(cfg, publish=not args.no_publish, subscribe=args.mode == "run").run()
    return 0


if __name__ == "__main__":
    sys.exit(main())
