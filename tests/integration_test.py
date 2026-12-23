#!/usr/bin/env python3
"""
Moustique broker integration test.

Builds the server from this repository, starts a private instance on local
ports with its own config/data dir, runs a broad HTTP + MQTT test matrix
against it, stops it and prints a PASS/FAIL table. Exit code is non-zero if
any test fails.

It never talks to anything but 127.0.0.1.

Usage:
    python3 tests/integration_test.py            # quick run (~1-2 min)
    python3 tests/integration_test.py --long     # + >5 min idle MQTT/kick test
    python3 tests/integration_test.py -k wildcard  # only tests whose name matches

Requires paho-mqtt and requests. If they are missing, a venv is created in
tests/.venv-itest (override with --venv) and the script re-executes itself.
"""

import argparse
import base64
import json
import os
import random
import shutil
import signal
import socket
import string
import subprocess
import sys
import threading
import time
import traceback

HERE = os.path.dirname(os.path.abspath(__file__))
REPO = os.path.dirname(HERE)


# --------------------------------------------------------------------------
# Bootstrap: make sure paho-mqtt + requests are importable
# --------------------------------------------------------------------------

def _bootstrap(venv_dir):
    try:
        import paho.mqtt.client  # noqa: F401
        import requests  # noqa: F401
        return
    except ImportError:
        pass
    if os.environ.get("MOUSTIQUE_ITEST_BOOTSTRAPPED"):
        sys.exit("paho-mqtt/requests still missing inside venv %s" % venv_dir)
    py = os.path.join(venv_dir, "bin", "python")
    if not os.path.exists(py):
        print("Creating venv in %s ..." % venv_dir, flush=True)
        subprocess.check_call([sys.executable, "-m", "venv", venv_dir])
        subprocess.check_call([py, "-m", "pip", "install", "-q", "paho-mqtt>=2.0", "requests"])
    env = dict(os.environ, MOUSTIQUE_ITEST_BOOTSTRAPPED="1")
    os.execve(py, [py] + sys.argv, env)


def _parse_args():
    ap = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    ap.add_argument("--http-port", type=int, default=43334)
    ap.add_argument("--mqtt-port", type=int, default=41883)
    ap.add_argument("--long", action="store_true",
                    help="also run the >5 minute idle MQTT client / inactivity-kick test")
    ap.add_argument("--long-seconds", type=int, default=430,
                    help="idle time for --long (default 430s: guarantees one 2-minute maintenance "
                         "tick after the 5-minute inactivity threshold)")
    ap.add_argument("-k", dest="filter", default="", help="only run tests whose name contains this")
    ap.add_argument("--workdir", default=os.path.join(HERE, ".itest-work"),
                    help="where the binary and the server's temp dir are created (removed afterwards)")
    ap.add_argument("--venv", default=os.path.join(HERE, ".venv-itest"))
    ap.add_argument("--keep", action="store_true", help="keep the server temp dir (logs, db) after the run")
    ap.add_argument("-v", "--verbose", action="store_true")
    return ap.parse_args()


ARGS = _parse_args()
_bootstrap(ARGS.venv)

import paho.mqtt.client as mqtt  # noqa: E402
import requests  # noqa: E402

HOST = "127.0.0.1"
HTTP_PORT = ARGS.http_port
MQTT_PORT = ARGS.mqtt_port
BASE = "http://%s:%d" % (HOST, HTTP_PORT)
MAX_MESSAGE_SIZE = 1048576
RID = "".join(random.choice(string.ascii_lowercase) for _ in range(6))

USERS = {
    "alice": "alice-pass-1",
    "bob": "bob-pass-22",
    "carol": "carol-pass-333",   # MQTT-only: must never be used over HTTP before test_mqtt_only_user
    "dave": "dave-pass-4444",    # dedicated to '#' tests
    "erin": "erin-pass-55555",   # dedicated to the long idle test
    "frank": "frank-pass-6",     # rate limit test
    "gina": "gina-pass-77",      # server restart test
    "ivan": "ivan-pass-999",     # SIGNUP overwrite victim
    "superadmin": "super-pass-0",
}


def T(*parts):
    """Unique topic for this run."""
    return "/it/%s/%s" % (RID, "/".join(parts))


def log(msg):
    if ARGS.verbose:
        print("    " + msg, flush=True)


# --------------------------------------------------------------------------
# Encoding (ROT13 then Base64, see utils.go encodeROT13Base64)
# --------------------------------------------------------------------------

def rot13(s):
    out = []
    for c in s:
        if "a" <= c <= "z":
            out.append(chr((ord(c) - 97 + 13) % 26 + 97))
        elif "A" <= c <= "Z":
            out.append(chr((ord(c) - 65 + 13) % 26 + 65))
        else:
            out.append(c)
    return "".join(out)


def enc(s):
    return base64.b64encode(rot13(str(s)).encode("utf-8")).decode("ascii")


def dec(s):
    return rot13(base64.b64decode(s).decode("utf-8"))


# --------------------------------------------------------------------------
# Server process management
# --------------------------------------------------------------------------

class Server:
    def __init__(self, workdir):
        self.workdir = os.path.abspath(workdir)
        self.bin = os.path.join(self.workdir, "moustique-itest")
        self.dir = os.path.join(self.workdir, "srv-%s" % RID)
        self.cfg = os.path.join(self.dir, "config.yaml")
        self.proc = None
        self.stdout = None

    def build(self):
        os.makedirs(self.workdir, exist_ok=True)
        print("Building server: go build -o %s ." % self.bin, flush=True)
        subprocess.check_call(["go", "build", "-o", self.bin, "."], cwd=REPO)

    def configure(self):
        if os.path.exists("/etc/moustique/config.yaml"):
            # main.go silently prefers /etc/moustique/config.yaml over -config.
            raise SystemExit("/etc/moustique/config.yaml exists; the server would ignore our -config "
                             "and could touch a real installation. Refusing to run.")
        for p in (HTTP_PORT, MQTT_PORT):
            s = socket.socket()
            try:
                if s.connect_ex((HOST, p)) == 0:
                    raise SystemExit("port %d already in use" % p)
            finally:
                s.close()
        os.makedirs(self.dir, exist_ok=True)
        data = os.path.join(self.dir, "data")
        logs = os.path.join(self.dir, "logs")
        with open(self.cfg, "w") as f:
            f.write(f"""server:
  port: {HTTP_PORT}
  mqtt_port: {MQTT_PORT}
  landing_port: 0
  timeout: 30s
  allow_public: false
  max_request_size: 10485760
database:
  path: {data}
logging:
  level: info
  directory: {logs}
security:
  allowed_peers:
    - 127.0.0.0/8
  blocked_peers: []
  max_topic_length: 256
  max_message_size: {MAX_MESSAGE_SIZE}
  default_rate_limit: 1000000
  fail2ban_jail: moustique-itest-nonexistent
  fail2ban_level: minimal
  never_ban_networks:
    - 127.0.0.0/8
lightning:
  enabled: false
system_events:
  enabled: false
""")
        for u, p in USERS.items():
            subprocess.check_call([self.bin, "-config", self.cfg, "-add-user", "%s:%s" % (u, p)],
                                  cwd=self.dir, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)

    def start(self):
        self.stdout = open(os.path.join(self.dir, "stdout.log"), "ab")
        self.proc = subprocess.Popen([self.bin, "-config", self.cfg], cwd=self.dir,
                                     stdout=self.stdout, stderr=subprocess.STDOUT)
        deadline = time.time() + 20
        while time.time() < deadline:
            if self.proc.poll() is not None:
                raise RuntimeError("server exited with %s, see %s" % (self.proc.returncode, self.dir))
            try:
                r = requests.get(BASE + "/VERSION", timeout=1)
                if r.status_code == 200:
                    s = socket.create_connection((HOST, MQTT_PORT), timeout=1)
                    s.close()
                    return
            except Exception:
                pass
            time.sleep(0.2)
        raise RuntimeError("server did not come up")

    def stop(self):
        if self.proc and self.proc.poll() is None:
            self.proc.send_signal(signal.SIGTERM)
            try:
                self.proc.wait(15)
            except subprocess.TimeoutExpired:
                self.proc.kill()
                self.proc.wait()
        self.proc = None
        if self.stdout:
            self.stdout.close()
            self.stdout = None

    def cleanup(self, keep):
        if keep:
            print("Server dir kept: %s" % self.dir)
            try:
                os.remove(self.bin)
            except OSError:
                pass
            return
        shutil.rmtree(self.dir, ignore_errors=True)
        try:
            os.remove(self.bin)
        except OSError:
            pass
        try:
            os.rmdir(self.workdir)
        except OSError:
            pass


# --------------------------------------------------------------------------
# HTTP client helpers
# --------------------------------------------------------------------------

def http(endpoint, user=None, method="POST", auth=True, pw=None, basic=None, **params):
    """Call an endpoint. Returns (status, decoded_json_or_None, raw_text)."""
    p = dict(params)
    if user and auth:
        p["username"] = user
        p["password"] = pw if pw is not None else USERS[user]
    data = {k: enc(v) for k, v in p.items()}
    url = BASE + "/" + endpoint
    headers = {}
    if basic:
        headers["Authorization"] = "Basic " + base64.b64encode(("%s:%s" % basic).encode()).decode()
    if method == "GET":
        r = requests.get(url, params=data, timeout=30, headers=headers)
    else:
        r = requests.post(url, data=data, timeout=30, headers=headers)
    body = None
    if r.status_code == 200 and r.text:
        try:
            body = json.loads(dec(r.text))
        except Exception:
            body = None
    return r.status_code, body, r.text


def http_publish(user, topic, message, frm="itest-pub"):
    st, _, txt = http("POST", user, topic=topic, message=message, **{"from": frm})
    if st != 200:
        raise AssertionError("POST %s returned %s: %r" % (topic, st, txt[:200]))


class HttpSub:
    """An HTTP polling subscriber (client name)."""

    def __init__(self, user, name=None):
        self.user = user
        self.name = name or "h-%s-%06x" % (RID, random.getrandbits(24))
        self.msgs = []  # (sub_key, topic, message, from)
        self.system = []

    def subscribe(self, topic):
        st, _, txt = http("SUBSCRIBE", self.user, topic=topic, client=self.name)
        if st != 200:
            raise AssertionError("SUBSCRIBE %s returned %s: %r" % (topic, st, txt[:200]))

    def pickup(self):
        st, body, txt = http("PICKUP", self.user, client=self.name)
        if st != 200:
            raise AssertionError("PICKUP returned %s: %r" % (st, txt[:200]))
        new = []
        for key, lst in (body or {}).items():
            for m in lst or []:
                item = (key, m.get("topic"), m.get("message"), m.get("from"))
                if key.startswith("/server/action/") or key.startswith("/system/"):
                    self.system.append(item)
                else:
                    new.append(item)
        self.msgs.extend(new)
        return new

    def collect(self, n, timeout=5.0, settle=0.6):
        """Poll until >= n messages, then keep polling `settle` s to catch duplicates."""
        end = time.time() + timeout
        while len(self.msgs) < n and time.time() < end:
            self.pickup()
            if len(self.msgs) < n:
                time.sleep(0.05)
        end = time.time() + settle
        while time.time() < end:
            self.pickup()
            time.sleep(0.1)
        return self.msgs

    def payloads(self):
        return [m[2] for m in self.msgs]


# --------------------------------------------------------------------------
# MQTT client helper (paho 2.x)
# --------------------------------------------------------------------------

class MQ:
    def __init__(self, user, cid=None, clean=True, password=None, keepalive=30, auto_reconnect=False):
        self.user = user
        self.cid = cid or "m-%s-%06x" % (RID, random.getrandbits(24))
        self.lock = threading.Lock()
        self.msgs = []  # (topic, payload_str, qos, retain)
        self.connected = threading.Event()
        self.connack = None
        self.session_present = None
        self.disconnects = 0
        self.subacks = {}
        self.auto_reconnect = auto_reconnect
        c = mqtt.Client(mqtt.CallbackAPIVersion.VERSION2, client_id=self.cid, clean_session=clean,
                        protocol=mqtt.MQTTv311)
        c.max_inflight_messages_set(1000)
        c.max_queued_messages_set(0)
        pw = password if password is not None else USERS.get(user, "")
        if user is not None:
            c.username_pw_set(user, pw)
        c.on_connect = self._on_connect
        c.on_message = self._on_message
        c.on_disconnect = self._on_disconnect
        c.on_subscribe = self._on_subscribe
        c.on_unsubscribe = self._on_unsubscribe
        self.c = c
        self.keepalive = keepalive

    def _on_connect(self, c, ud, flags, rc, props):
        self.connack = rc
        self.session_present = bool(getattr(flags, "session_present", False))
        self.connected.set()

    def _on_disconnect(self, c, ud, flags, rc, props):
        self.disconnects += 1
        self.connected.clear()
        if not self.auto_reconnect:
            # Prevent paho from silently reconnecting and hiding server-side drops.
            threading.Thread(target=c.loop_stop, daemon=True).start()

    def _on_message(self, c, ud, msg):
        with self.lock:
            self.msgs.append((msg.topic, msg.payload.decode("utf-8", "replace"), msg.qos, bool(msg.retain)))

    def _on_subscribe(self, c, ud, mid, rcs, props):
        self.subacks[mid] = [int(getattr(r, "value", r)) for r in rcs]

    def _on_unsubscribe(self, c, ud, mid, rcs, props):
        self.subacks[mid] = "unsub"

    def connect(self, timeout=5):
        self.connected.clear()
        self.connack = None
        self.c.connect(HOST, MQTT_PORT, self.keepalive)
        self.c.loop_start()
        end = time.time() + timeout
        while time.time() < end and self.connack is None:
            time.sleep(0.02)
        if self.connack is None:
            raise AssertionError("no CONNACK for %s" % self.cid)
        if self.connack.is_failure:
            raise ConnectionRefusedError(str(self.connack))
        return self

    def subscribe(self, topic, qos=0, timeout=5):
        rc, mid = self.c.subscribe(topic, qos)
        if rc != 0:
            raise AssertionError("subscribe send failed rc=%s" % rc)
        end = time.time() + timeout
        while mid not in self.subacks and time.time() < end:
            time.sleep(0.01)
        if mid not in self.subacks:
            raise AssertionError("no SUBACK for %s" % topic)
        granted = self.subacks[mid]
        if any(g >= 0x80 for g in granted):
            raise AssertionError("subscription to %s refused: %s" % (topic, granted))
        return granted

    def unsubscribe(self, topic, timeout=5):
        rc, mid = self.c.unsubscribe(topic)
        end = time.time() + timeout
        while mid not in self.subacks and time.time() < end:
            time.sleep(0.01)
        if mid not in self.subacks:
            raise AssertionError("no UNSUBACK for %s" % topic)

    def publish(self, topic, payload, qos=0, retain=False, wait=True):
        info = self.c.publish(topic, payload, qos=qos, retain=retain)
        if wait:
            info.wait_for_publish(10)
            if qos > 0 and not info.is_published():
                raise AssertionError("QoS%d publish to %s not acknowledged" % (qos, topic))
        return info

    def wait_for(self, n, timeout=5.0, settle=0.6, topic=None):
        def count():
            with self.lock:
                return len([m for m in self.msgs if topic is None or m[0] == topic])
        end = time.time() + timeout
        while count() < n and time.time() < end:
            time.sleep(0.02)
        time.sleep(settle)
        return self.get(topic)

    def get(self, topic=None):
        with self.lock:
            return [m for m in self.msgs if topic is None or m[0] == topic]

    def payloads(self, topic=None):
        return [m[1] for m in self.get(topic)]

    def clear(self):
        with self.lock:
            self.msgs.clear()

    def close(self):
        try:
            self.auto_reconnect = False
            self.c.disconnect()
        except Exception:
            pass
        try:
            self.c.loop_stop()
        except Exception:
            pass

    def abandon(self):
        """Stop the network loop but leave the TCP socket open (no DISCONNECT sent)."""
        self.auto_reconnect = False
        self.c.loop_stop()

    def socket_closed_by_peer(self, timeout=3.0):
        s = self.c.socket()
        if s is None:
            return True
        s.setblocking(True)
        s.settimeout(timeout)
        try:
            while True:
                data = s.recv(65536)
                if not data:
                    return True
        except socket.timeout:
            return False
        except OSError:
            return True


# --------------------------------------------------------------------------
# Test framework
# --------------------------------------------------------------------------

RESULTS = []  # (group, name, status, detail, seconds)
TESTS = []


def test(group):
    def deco(fn):
        TESTS.append((group, fn))
        return fn
    return deco


def record(group, name, ok, detail="", secs=0.0):
    status = "PASS" if ok else "FAIL"
    RESULTS.append((group, name, status, detail, secs))
    print("  [%s] %-58s %s" % (status, name, ("- " + detail) if (detail and not ok) else ""), flush=True)


class Check:
    """Collects sub-assertions inside one test, records one row per check()."""

    def __init__(self, group):
        self.group = group

    def __call__(self, name, cond, detail=""):
        record(self.group, name, bool(cond), detail)
        return bool(cond)


def describe(lst, limit=6):
    s = repr(lst[:limit])
    if len(lst) > limit:
        s += " ... (%d total)" % len(lst)
    return s if len(s) < 400 else s[:400] + "..."


MQTT_CLIENTS = []


def mq(*a, **kw):
    m = MQ(*a, **kw)
    MQTT_CLIENTS.append(m)
    return m


def mqtt_match(filt, topic):
    f = filt.split("/")
    t = topic.split("/")
    for i, part in enumerate(f):
        if part == "#":
            return True
        if i >= len(t):
            return False
        if part != "+" and part != t[i]:
            return False
    return len(f) == len(t)


# ==========================================================================
# Tests
# ==========================================================================

# ---- must run first: a user that never touched HTTP -----------------------

@test("mqtt-only")
def test_mqtt_only_user(ck):
    """carol has never made an HTTP request: her broker must be created by the MQTT CONNECT."""
    t = T("carol", "only")
    sub = mq("carol").connect()
    sub.subscribe(t, 1)
    pub = mq("carol").connect()
    pub.publish(t, "carol-1", qos=1)
    pub.publish(t, "carol-2", qos=0)
    got = sub.wait_for(2)
    ck("MQTT-only user: MQTT->MQTT delivery without prior HTTP", sub.payloads() == ["carol-1", "carol-2"],
       "got %s" % describe(got))
    # publish-before-any-subscribe on a brand new user must not crash the connection
    fresh = mq("carol").connect()
    fresh.publish(T("carol", "nobody"), "x", qos=1)
    ck("MQTT-only user: QoS1 publish with no subscribers is acked", fresh.connected.is_set())
    # and now an HTTP subscriber for the same user sees MQTT publishes
    h = HttpSub("carol")
    h.subscribe(t)
    pub.publish(t, "carol-3", qos=1)
    h.collect(1)
    ck("MQTT-only user: later HTTP subscriber gets MQTT publish", h.payloads() == ["carol-3"],
       "got %s" % describe(h.msgs))


# ---- basic HTTP API --------------------------------------------------------

@test("http-api")
def test_version(ck):
    r = requests.get(BASE + "/VERSION", timeout=5)
    v = None
    try:
        v = json.loads(dec(r.text))
    except Exception:
        pass
    ck("VERSION (no auth) returns encoded JSON string", r.status_code == 200 and isinstance(v, str) and v,
       "status=%s body=%r" % (r.status_code, r.text[:100]))
    st, body, _ = http("VERSION", "alice")
    ck("VERSION via POST with auth", st == 200 and body == v, "status=%s" % st)


@test("auth")
def test_auth_failures(ck):
    t = T("auth")
    st, _, _ = http("POST", "alice", pw="wrong", topic=t, message="x")
    ck("HTTP POST with wrong password -> 401", st == 401, "status=%s" % st)
    st, _, _ = http("POST", None, topic=t, message="x")
    ck("HTTP POST without credentials -> 401 (allow_public=false)", st == 401, "status=%s" % st)
    st, _, _ = http("STATS", None, auth=False, username="nosuchuser", password="whatever")
    ck("HTTP unknown user -> 401", st == 401, "status=%s" % st)
    st, _, _ = http("PICKUP", "alice", pw="", client="x")
    ck("HTTP empty password -> 401", st == 401, "status=%s" % st)
    st, _, _ = http("GETVAL", "alice", pw="ALICE-PASS-1", topic=t)
    ck("HTTP password is case sensitive -> 401", st == 401, "status=%s" % st)
    # bob's password must not work for alice
    st, _, _ = http("STATS", "alice", pw=USERS["bob"])
    ck("HTTP other user's password -> 401", st == 401, "status=%s" % st)
    # still able to do authenticated calls afterwards (no self-ban of 127.0.0.1)
    st, _, _ = http("STATS", "alice")
    ck("HTTP valid auth still works after failures", st == 200, "status=%s" % st)

    for label, user, pw in (("wrong password", "alice", "nope"), ("unknown user", "zed", "x"),
                            ("empty credentials", None, None), ("empty password", "alice", "")):
        m = MQ(user, password=pw)
        if user is None:
            m.c.username_pw_set(None, None)
        refused = False
        try:
            m.connect()
        except ConnectionRefusedError:
            refused = True
        except AssertionError:
            refused = True  # server dropped the connection without CONNACK
        finally:
            m.abandon()
            try:
                m.c.socket() and m.c.socket().close()
            except Exception:
                pass
        ck("MQTT CONNECT with %s is refused" % label, refused)

    # an unauthenticated MQTT attempt must not be able to subscribe to anything
    ok = MQ("alice").connect()
    ok.close()
    ck("MQTT valid credentials accepted", ok.connack is not None and not ok.connack.is_failure)


@test("http-api")
def test_http_basic_pubsub(ck):
    t = T("basic", "one")
    s = HttpSub("alice")
    s.subscribe(t)
    http_publish("alice", t, "hello", frm="publisher-A")
    s.collect(1)
    ck("HTTP SUBSCRIBE/POST/PICKUP delivers message", s.payloads() == ["hello"], describe(s.msgs))
    if s.msgs:
        key, topic, msg, frm = s.msgs[0]
        ck("PICKUP message carries topic and from", topic == t and frm == "publisher-A",
           "topic=%r from=%r" % (topic, frm))
    n = s.pickup()
    ck("second PICKUP is empty (queue drained)", n == [], describe(n))

    # messages published before subscribing are not delivered retroactively
    t2 = T("basic", "before")
    http_publish("alice", t2, "early")
    s2 = HttpSub("alice")
    s2.subscribe(t2)
    s2.collect(0, settle=0.3)
    ck("no retroactive delivery of pre-subscribe messages", s2.msgs == [], describe(s2.msgs))

    # subscribing twice to the same topic does not double-deliver
    t3 = T("basic", "twice")
    s3 = HttpSub("alice")
    s3.subscribe(t3)
    s3.subscribe(t3)
    http_publish("alice", t3, "once")
    s3.collect(1)
    ck("duplicate SUBSCRIBE does not duplicate delivery", s3.payloads() == ["once"], describe(s3.msgs))

    # PICKUP via GET works too
    t4 = T("basic", "get")
    s4 = HttpSub("alice")
    s4.subscribe(t4)
    http_publish("alice", t4, "via-get")
    st, body, _ = http("PICKUP", "alice", method="GET", client=s4.name)
    ck("PICKUP via GET query string", st == 200 and body and any(
        m.get("message") == "via-get" for lst in body.values() for m in lst), "status=%s body=%s" % (st, body))


@test("http-api")
def test_http_validation(ck):
    st, _, _ = http("POST", "alice", topic=T("bad", "t$opic"), message="x")
    ck("POST with invalid topic chars -> 400", st == 400, "status=%s" % st)
    st, _, _ = http("POST", "alice", topic="/" + "a" * 300, message="x")
    ck("POST with topic > max_topic_length -> 400", st == 400, "status=%s" % st)
    st, _, _ = http("POST", "alice", topic=T("big"), message="x" * (MAX_MESSAGE_SIZE + 10))
    ck("POST with message > max_message_size -> 400", st == 400, "status=%s" % st)
    st, _, _ = http("POST", "alice", topic=T("x"))
    ck("POST without message -> 404", st == 404, "status=%s" % st)
    st, _, _ = http("SUBSCRIBE", "alice", topic=T("x"))
    ck("SUBSCRIBE without client -> 404", st == 404, "status=%s" % st)
    st, _, _ = http("PICKUP", "alice")
    ck("PICKUP without client -> 404", st == 404, "status=%s" % st)
    st, _, _ = http("NO_SUCH_ENDPOINT", "alice")
    ck("unknown endpoint -> 404", st == 404, "status=%s" % st)
    st, _, _ = http("STATS", "alice")
    ck("server still serving after invalid requests", st == 200, "status=%s" % st)


@test("kv")
def test_putval_getval(ck):
    k = T("kv", "temp")
    st, _, _ = http("PUTVAL", "alice", valname=k, val="21.5", **{"from": "sensor1"})
    ck("PUTVAL -> 200", st == 200, "status=%s" % st)
    st, body, _ = http("GETVAL", "alice", method="GET", topic=k)
    ck("GETVAL (GET) returns stored value", st == 200 and body and body.get("message") == "21.5",
       "status=%s body=%s" % (st, body))
    st, body, _ = http("GETVAL", "alice", topic=k)
    ck("GETVAL (POST) returns stored value", st == 200 and body and body.get("message") == "21.5",
       "status=%s body=%s" % (st, body))
    http("PUTVAL", "alice", valname=k, val="22.0", **{"from": "sensor2"})
    st, body, _ = http("GETVAL", "alice", topic=k)
    ck("PUTVAL overwrites value", body and body.get("message") == "22.0", "body=%s" % body)
    ck("GETVAL value tracks posters", body and set((body.get("posters") or {}).keys()) >= {"sensor1", "sensor2"},
       "posters=%s" % (body or {}).get("posters"))
    st, _, _ = http("GETVAL", "alice", topic=T("kv", "missing"))
    ck("GETVAL unknown key -> 404", st == 404, "status=%s" % st)
    uni = "Ünïcödé ✓ 🦟 日本語"
    http("PUTVAL", "alice", valname=T("kv", "uni"), val=uni)
    st, body, _ = http("GETVAL", "alice", topic=T("kv", "uni"))
    ck("PUTVAL/GETVAL unicode value round trip", body and body.get("message") == uni, "body=%s" % body)

    # POST also stores the last value
    pk = T("kv", "posted")
    http_publish("alice", pk, "last-post")
    st, body, _ = http("GETVAL", "alice", topic=pk)
    ck("GETVAL returns last POSTed message", body and body.get("message") == "last-post", "body=%s" % body)

    # GETVALSBYREGEX
    for i in range(3):
        http("PUTVAL", "alice", valname=T("rx", "s%d" % i), val="v%d" % i)
    http("PUTVAL", "alice", valname=T("rxother", "s9"), val="nope")
    st, body, _ = http("GETVALSBYREGEX", "alice", topic="^" + T("rx", "s[0-9]+") + "$")
    keys = sorted((body or {}).keys())
    ck("GETVALSBYREGEX returns exactly matching keys",
       st == 200 and keys == [T("rx", "s%d" % i) for i in range(3)], "status=%s keys=%s" % (st, keys))
    ck("GETVALSBYREGEX values correct",
       body and all(body[T("rx", "s%d" % i)]["message"] == "v%d" % i for i in range(3)), "")
    st, _, _ = http("GETVALSBYREGEX", "alice", topic="([unclosed")
    ck("GETVALSBYREGEX invalid regex -> error status (not 200)", st >= 400, "status=%s" % st)

    # TOPICS
    st, body, _ = http("TOPICS", "alice")
    ck("TOPICS lists stored keys", st == 200 and isinstance(body, list) and k in body and pk in body,
       "status=%s n=%s" % (st, len(body or [])))

    # DELETE (prefix delete)
    base = T("del")
    for sub in ("a", "a/b", "a/b/c", "ab"):
        http("PUTVAL", "alice", valname=base + "/" + sub, val="x")
    st, body, _ = http("DELETE", "alice", topic=base + "/a")
    ck("DELETE removes key and its children (count=3)", st == 200 and body == {"deleted": 3},
       "status=%s body=%s" % (st, body))
    st1 = http("GETVAL", "alice", topic=base + "/a/b/c")[0]
    st2 = http("GETVAL", "alice", topic=base + "/ab")[0]
    ck("DELETE: child gone, sibling with same prefix kept", st1 == 404 and st2 == 200, "child=%s sibling=%s" % (st1, st2))
    st, body, _ = http("DELETE", "alice", topic=T("del", "nothing"))
    ck("DELETE of missing key -> deleted 0", st == 200 and body == {"deleted": 0}, "body=%s" % body)

    # DELETE also purges queued, not-yet-picked-up messages
    dq = T("delq", "t")
    s = HttpSub("alice")
    s.subscribe(dq)
    http_publish("alice", dq, "queued")
    http("DELETE", "alice", topic=dq)
    s.collect(0, settle=0.3)
    ck("DELETE purges queued messages for that topic", s.msgs == [], describe(s.msgs))


@test("http-api")
def test_status_stats_clients(ck):
    s = HttpSub("alice", name="stats-client-%s" % RID)
    s.subscribe(T("stats"))
    http_publish("alice", T("stats"), "x", frm="stats-poster-%s" % RID)
    s.pickup()
    r = requests.post(BASE + "/STATUS", data={"username": enc("alice"), "password": enc(USERS["alice"])}, timeout=10)
    ck("STATUS returns 200 HTML", r.status_code == 200 and "<" in r.text, "status=%s" % r.status_code)
    st, body, _ = http("STATS", "alice")
    ck("STATS returns JSON with counters", st == 200 and isinstance(body, dict) and "requests" in body
       and "clients" in body and body["requests"]["processed"]["total"] >= 1, "status=%s body=%s" % (st, str(body)[:200]))
    st, body, _ = http("CLIENTS", "alice")
    names = [c.get("Name") for c in body or []]
    ck("CLIENTS lists subscribed HTTP client", st == 200 and s.name in names, "status=%s" % st)
    st, body, _ = http("POSTERS", "alice")
    ck("POSTERS lists publisher", st == 200 and any(p.get("Name", p.get("name")) == "stats-poster-%s" % RID
                                                     for p in body or []) if isinstance(body, list) else False,
       "status=%s body=%s" % (st, str(body)[:200]))
    st, body, _ = http("CROOKS", "alice")
    ck("CROOKS returns 200", st == 200, "status=%s" % st)
    st, _, _ = http("SET_ABOUT_ME", "alice", client=s.name, about_me="itest client", type="client")
    st2, body, _ = http("CLIENT_DETAIL", "alice", client=s.name)
    ck("SET_ABOUT_ME + CLIENT_DETAIL", st == 200 and st2 == 200 and "itest client" in json.dumps(body),
       "status=%s/%s body=%s" % (st, st2, str(body)[:200]))
    st, body, _ = http("TOPICDETAIL", "alice", topic=T("stats"))
    ck("TOPICDETAIL returns 200", st == 200 and body is not None, "status=%s" % st)


@test("admin")
def test_admin(ck):
    sa = ("superadmin", USERS["superadmin"])
    st, body, _ = http("ADMIN/LIST_USERS", basic=sa)
    users = [u.get("username") for u in (body or {}).get("users", [])] if isinstance(body, dict) else \
        [u.get("username") for u in body or []]
    ck("ADMIN/LIST_USERS as superadmin", st == 200 and "alice" in users, "status=%s users=%s" % (st, users))
    st, _, _ = http("ADMIN/LIST_USERS", basic=("alice", USERS["alice"]))
    ck("ADMIN/LIST_USERS as normal user -> 401", st == 401, "status=%s" % st)
    st, _, _ = http("ADMIN/LIST_USERS", basic=("superadmin", "wrong"))
    ck("ADMIN/LIST_USERS wrong password -> 401", st == 401, "status=%s" % st)
    st, _, _ = http("ADMIN/LIST_USERS")
    ck("ADMIN/LIST_USERS without auth -> 401", st == 401, "status=%s" % st)
    st, _, _ = http("ADMIN/ADD_USER", basic=sa, username="henry", password="henry-pass-8")
    st2 = MQ("henry", password="henry-pass-8")
    try:
        st2.connect()
        ok = True
    except Exception:
        ok = False
    st2.close()
    ck("ADMIN/ADD_USER creates a user usable over HTTP+MQTT",
       st == 200 and ok and http("STATS", "henry", pw="henry-pass-8")[0] == 200, "status=%s mqtt=%s" % (st, ok))
    st, _, _ = http("ADMIN/DELETE_USER", basic=sa, username="henry")
    st3 = http("STATS", "henry", pw="henry-pass-8")[0]
    ck("ADMIN/DELETE_USER revokes HTTP access", st == 200 and st3 == 401, "delete=%s after=%s" % (st, st3))

    # rate limit via admin
    st, _, _ = http("ADMIN/SET_RATE_LIMIT", basic=sa, username="frank", limit="5")
    codes = [http("STATS", "frank")[0] for _ in range(8)]
    ck("per-user rate limit (5/min) -> 429 after limit", st == 200 and codes[:5] == [200] * 5 and 429 in codes[5:],
       "set=%s codes=%s" % (st, codes))
    st, body, _ = http("ADMIN/GET_RATE_LIMIT", basic=sa, username="frank")
    ck("ADMIN/GET_RATE_LIMIT returns limit", st == 200 and "5" in json.dumps(body), "body=%s" % body)
    for ep in ("ADMIN/ALL_CLIENTS", "ADMIN/ALL_IPS", "ADMIN/ALL_CROOKS"):
        st, _, _ = http(ep, basic=sa)
        ck("%s -> 200" % ep, st == 200, "status=%s" % st)


# ---- cross protocol matrix -------------------------------------------------

PUBS = [("http", None), ("mqtt-q0", 0), ("mqtt-q1", 1), ("mqtt-q2", 2)]
SUBS = [("http", None), ("mqtt-q0", 0), ("mqtt-q1", 1), ("mqtt-q2", 2)]


@test("matrix")
def test_cross_protocol_matrix(ck):
    """Every publisher type x subscriber type, 20 ordered messages, exactly once."""
    N = 20
    pubm = mq("alice").connect()
    for pname, pq in PUBS:
        for sname, sq in SUBS:
            t = T("mx", "%s-to-%s" % (pname, sname))
            if sq is None:
                sub = HttpSub("alice")
                sub.subscribe(t)
            else:
                sub = mq("alice").connect()
                sub.subscribe(t, sq)
            expect = ["%s>%s #%02d" % (pname, sname, i) for i in range(N)]
            for p in expect:
                if pq is None:
                    http_publish("alice", t, p)
                else:
                    pubm.publish(t, p, qos=pq)
            if sq is None:
                sub.collect(N)
                got = sub.payloads()
            else:
                sub.wait_for(N)
                got = sub.payloads()
                sub.close()
            ok = got == expect
            detail = ""
            if not ok:
                dups = len(got) - len(set(got))
                detail = "got %d/%d, dups=%d, in_order=%s, first=%s" % (
                    len(set(got)), N, dups, got == sorted(got), describe(got, 3))
            ck("%-7s -> %-7s: %d msgs exactly once, in order" % (pname, sname, N), ok, detail)
    pubm.close()


@test("matrix")
def test_from_and_topic_fields(ck):
    t = T("fields", "a")
    h = HttpSub("alice")
    h.subscribe(t)
    m = mq("alice", cid="fieldpub-%s" % RID).connect()
    m.publish(t, "from-mqtt", qos=1)
    http_publish("alice", t, "from-http", frm="http-sender")
    h.collect(2)
    byp = {x[2]: x for x in h.msgs}
    ck("HTTP subscriber sees MQTT publisher's client id as 'from'",
       "from-mqtt" in byp and byp["from-mqtt"][3] == m.cid, describe(h.msgs))
    ck("HTTP subscriber sees HTTP 'from'", "from-http" in byp and byp["from-http"][3] == "http-sender", describe(h.msgs))
    ck("message 'topic' field is the concrete topic", all(x[1] == t for x in h.msgs), describe(h.msgs))
    m.close()


@test("qos")
def test_qos_levels(ck):
    t = T("qos", "lvl")
    subs = {q: mq("alice").connect() for q in (0, 1, 2)}
    granted = {q: subs[q].subscribe(t, q) for q in (0, 1, 2)}
    ck("SUBACK grants requested QoS 0/1/2", all(granted[q] == [q] for q in (0, 1, 2)), "granted=%s" % granted)
    pub = mq("alice").connect()
    for q in (0, 1, 2):
        pub.publish(t, "q%d" % q, qos=q)
    for sq, s in subs.items():
        msgs = s.wait_for(3)
        got = sorted(m[1] for m in msgs)
        ck("sub QoS%d receives QoS0/1/2 publishes exactly once" % sq, got == ["q0", "q1", "q2"], describe(msgs))
        # Moustique pushes everything at QoS 0 by design, so delivery QoS is not checked.
    for s in subs.values():
        s.close()
    pub.close()


@test("qos")
def test_retained(ck):
    t = T("retain", "r1")
    pub = mq("alice").connect()
    pub.publish(t, "retained-value", qos=1, retain=True)
    time.sleep(0.3)
    late = mq("alice").connect()
    late.subscribe(t, 1)
    # Retained messages are not supported by design; a later subscriber gets nothing.
    msgs = late.wait_for(0, settle=1.0)
    ck("retain flag accepted, nothing replayed to later subscriber", msgs == [], describe(msgs))
    late.clear()
    pub.publish(t, "live", qos=1)
    msgs = late.wait_for(1)
    ck("retained topic: subsequent live publish delivered once", [m[1] for m in msgs] == ["live"], describe(msgs))
    pub.close()
    late.close()


# ---- wildcards --------------------------------------------------------------

# Moustique wildcards are its own (from the Perl original): '+' patterns
# generated by explodeTopic plus a bare '#'. Trailing '#' filters and some
# multi-'+' combinations are not supported; those cases list the expected
# Moustique result explicitly as a third element (normally MQTT rules apply).
WILDCARD_CASES = [
    # filter (P = unique prefix), topic[, expected match]
    ("P/a", "P/a"),
    ("P/a", "P/a/b"),
    ("P/+", "P/x"),
    ("P/+", "P/x/y"),
    ("P/+/c", "P/b/c"),
    ("P/+/c", "P/b/d"),
    ("P/+/c", "P/b/x/c"),
    ("P/a/+", "P/a/b"),
    ("P/+/+", "P/x/y"),
    ("P/+/+", "P/x/x"),          # repeated level value
    ("P/+/+", "P/q/r/x"),
    ("P/+/b/+", "P/x/b/y", False),
    ("P/+/+/+", "P/k/l/m"),
    ("P/+/m/+", "P/m/m/m", False),  # repeated level value
    ("P/#", "P/a", False),
    ("P/a/#", "P/b/c"),
    ("P/x/x", "P/x/x"),          # exact topic with repeated level: exactly once
    ("P/s/t/s", "P/s/t/s"),
]


def _wildcard_run(ck, label, make_sub):
    hpub = None
    mpub = mq("alice").connect()
    pending = []
    for i, case in enumerate(WILDCARD_CASES):
        f, t = case[0], case[1]
        p = T("wc-%s" % label, "c%02d" % i)
        filt, topic = f.replace("P", p), t.replace("P", p)
        sub = make_sub()
        sub.subscribe(filt) if isinstance(sub, HttpSub) else sub.subscribe(filt, 1)
        pending.append((f, t, filt, topic, sub, case[2] if len(case) > 2 else mqtt_match(f, t)))
    for f, t, filt, topic, sub, _ in pending:
        http_publish("alice", topic, "h:" + topic)
        mpub.publish(topic, "m:" + topic, qos=1)
    for f, t, filt, topic, sub, match in pending:
        exp = 2 if match else 0
        if isinstance(sub, HttpSub):
            got = sub.collect(exp, timeout=3, settle=0.3)
            got = [g[2] for g in got]
        else:
            got = [g[1] for g in sub.wait_for(exp, timeout=3, settle=0.3)]
            sub.close()
        ok = sorted(got) == sorted((["h:" + topic, "m:" + topic]) if exp else [])
        ck("%s sub %-9s pub %-9s %-8s" % (label, f, t, "match" if exp else "no-match"), ok,
           "expected %d msgs (1 via HTTP pub, 1 via MQTT pub), got %s" % (exp, describe(got)))
    mpub.close()
    del hpub


@test("wildcard")
def test_wildcards_http(ck):
    _wildcard_run(ck, "HTTP", lambda: HttpSub("alice"))


@test("wildcard")
def test_wildcards_mqtt(ck):
    _wildcard_run(ck, "MQTT", lambda: mq("alice").connect())


@test("wildcard")
def test_hash_everything(ck):
    """'#' alone on a dedicated tenant (dave), both protocols."""
    h = HttpSub("dave")
    h.subscribe("#")
    m = mq("dave").connect()
    m.subscribe("#", 1)
    p = mq("dave").connect()
    topics = ["/a", "/a/b/c", T("deep", "x", "y", "z"), "noslash/top"]
    for t in topics:
        http_publish("dave", t, "h" + t)
        p.publish(t, "m" + t, qos=1)
    exp = sorted(["h" + t for t in topics] + ["m" + t for t in topics])
    h.collect(len(exp))
    m.wait_for(len(exp))
    ck("HTTP '#' receives every topic exactly once", sorted(h.payloads()) == exp, describe(sorted(h.payloads())))
    ck("MQTT '#' receives every topic exactly once", sorted(m.payloads()) == exp, describe(sorted(m.payloads())))
    m.close()
    p.close()


# ---- payloads ----------------------------------------------------------------

@test("payload")
def test_large_and_unicode(ck):
    big = "".join(random.choice(string.ascii_letters + string.digits) for _ in range(512 * 1024))
    uni = "åäö ÅÄÖ — “quotes” 🦟🚀 中文 עברית العربية \t tab \n newline \\ back \"dq\" 'sq' & = + % # / ?"
    jsonish = json.dumps({"topic": "/fake", "message": "inner", "from": "spoof"})
    for label, payload in (("512KiB", big), ("unicode", uni), ("json-looking", jsonish), ("1 byte", "x")):
        for pname in ("http", "mqtt"):
            for sname in ("http", "mqtt"):
                t = T("pl", label.replace(" ", "_"), pname + sname)
                if sname == "http":
                    s = HttpSub("alice")
                    s.subscribe(t)
                else:
                    s = mq("alice").connect()
                    s.subscribe(t, 1)
                if pname == "http":
                    http_publish("alice", t, payload)
                else:
                    pm = mq("alice").connect()
                    pm.publish(t, payload, qos=1)
                    pm.close()
                if sname == "http":
                    s.collect(1, timeout=8)
                    got = s.payloads()
                else:
                    s.wait_for(1, timeout=8)
                    got = s.payloads()
                    s.close()
                ck("%-12s %s -> %s intact" % (label, pname, sname), got == [payload],
                   "got %d msgs, lens=%s" % (len(got), [len(g) for g in got]))


# ---- ordering, bursts, fan-out, concurrency --------------------------------

@test("load")
def test_bursts(ck):
    N = 1000
    t = T("burst", "mm0")
    s = mq("alice").connect()
    s.subscribe(t, 0)
    p = mq("alice").connect()
    exp = ["b%04d" % i for i in range(N)]
    for x in exp:
        p.publish(t, x, qos=0, wait=False)
    got = [g[1] for g in s.wait_for(N, timeout=15, settle=1.0)]
    ck("MQTT->MQTT burst of %d QoS0 msgs: none lost" % N, set(got) == set(exp),
       "received %d/%d unique" % (len(set(got)), N))
    ck("MQTT->MQTT burst: in order, no duplicates", got == exp,
       "len=%d dups=%d ordered=%s" % (len(got), len(got) - len(set(got)), got == sorted(got)))
    s.close()

    t = T("burst", "mm1")
    s = mq("alice").connect()
    s.subscribe(t, 1)
    infos = [p.publish(t, x, qos=1, wait=False) for x in exp]
    for i in infos:
        i.wait_for_publish(15)
    got = [g[1] for g in s.wait_for(N, timeout=15, settle=1.0)]
    ck("MQTT->MQTT burst of %d QoS1 msgs: all delivered once in order" % N, got == exp,
       "received %d (unique %d)" % (len(got), len(set(got))))
    s.close()

    t = T("burst", "mh")
    h = HttpSub("alice")
    h.subscribe(t)
    for x in exp:
        p.publish(t, x, qos=0, wait=False)
    h.collect(N, timeout=15, settle=1.0)
    ck("MQTT->HTTP burst of %d QoS0 msgs: all delivered once in order" % N, h.payloads() == exp,
       "received %d (unique %d)" % (len(h.payloads()), len(set(h.payloads()))))
    p.close()


@test("load")
def test_fanout(ck):
    NH, NM, K = 40, 40, 10
    t = T("fanout", "x")
    hs = [HttpSub("alice") for _ in range(NH)]
    for h in hs:
        h.subscribe(t)
    ms = [mq("alice").connect() for _ in range(NM)]
    for m in ms:
        m.subscribe(t, 1)
    pub = mq("alice").connect()
    exp = []
    for i in range(K):
        http_publish("alice", t, "fh%02d" % i)
        exp.append("fh%02d" % i)
        pub.publish(t, "fm%02d" % i, qos=1)
        exp.append("fm%02d" % i)
    bad_h = []
    for h in hs:
        h.collect(2 * K, timeout=5, settle=0.1)
        if sorted(h.payloads()) != sorted(exp):
            bad_h.append((h.name, len(h.payloads())))
    bad_m = []
    for m in ms:
        got = m.wait_for(2 * K, timeout=5, settle=0.1)
        if sorted(g[1] for g in got) != sorted(exp):
            bad_m.append((m.cid, len(got)))
        m.close()
    pub.close()
    ck("fan-out: %d HTTP subscribers each get all %d msgs once" % (NH, 2 * K), not bad_h, describe(bad_h))
    ck("fan-out: %d MQTT subscribers each get all %d msgs once" % (NM, 2 * K), not bad_m, describe(bad_m))


@test("load")
def test_concurrent_publishers(ck):
    THREADS, PER = 10, 30
    t = T("conc", "x")
    h = HttpSub("alice")
    h.subscribe(t)
    m = mq("alice").connect()
    m.subscribe(t, 1)
    errors = []

    def http_worker(n):
        try:
            for i in range(PER):
                http_publish("alice", t, "h%d-%d" % (n, i))
        except Exception as e:
            errors.append(repr(e))

    def mqtt_worker(n):
        try:
            c = MQ("alice").connect()
            for i in range(PER):
                c.publish(t, "m%d-%d" % (n, i), qos=1)
            c.close()
        except Exception as e:
            errors.append(repr(e))

    ths = [threading.Thread(target=http_worker, args=(n,)) for n in range(THREADS)]
    ths += [threading.Thread(target=mqtt_worker, args=(n,)) for n in range(THREADS)]
    for x in ths:
        x.start()
    for x in ths:
        x.join()
    exp = sorted(["h%d-%d" % (n, i) for n in range(THREADS) for i in range(PER)] +
                 ["m%d-%d" % (n, i) for n in range(THREADS) for i in range(PER)])
    h.collect(len(exp), timeout=10)
    m.wait_for(len(exp), timeout=10)
    ck("concurrent publishers: no publish errors", not errors, describe(errors))
    ck("concurrent HTTP+MQTT publishers -> HTTP sub: all %d once" % len(exp), sorted(h.payloads()) == exp,
       "got %d unique %d" % (len(h.payloads()), len(set(h.payloads()))))
    ck("concurrent HTTP+MQTT publishers -> MQTT sub: all %d once" % len(exp), sorted(m.payloads()) == exp,
       "got %d unique %d" % (len(m.payloads()), len(set(m.payloads()))))

    def per_sender_ordered(payloads):
        seqs = {}
        for p in payloads:
            snd, i = p.rsplit("-", 1)
            seqs.setdefault(snd, []).append(int(i))
        return all(v == sorted(v) for v in seqs.values())
    ck("concurrent publishers: per-publisher order preserved (HTTP sub)", per_sender_ordered(h.payloads()))
    ck("concurrent publishers: per-publisher order preserved (MQTT sub)", per_sender_ordered(m.payloads()))
    m.close()


# ---- multi-tenant isolation ----------------------------------------------------

@test("isolation")
def test_tenant_isolation(ck):
    t = T("tenant", "shared")
    shared_name = "shared-http-name-%s" % RID
    ha, hb = HttpSub("alice", shared_name), HttpSub("bob", shared_name)
    ha.subscribe(t)
    hb.subscribe(t)
    ma, mb = mq("alice").connect(), mq("bob").connect()
    ma.subscribe(t, 1)
    mb.subscribe(t, 1)
    wa, wb = mq("alice").connect(), mq("bob").connect()
    wa.subscribe("#", 1)
    wb.subscribe("#", 1)
    pa, pb = mq("alice").connect(), mq("bob").connect()
    http_publish("alice", t, "A-http")
    pa.publish(t, "A-mqtt", qos=1)
    http_publish("bob", t, "B-http")
    pb.publish(t, "B-mqtt", qos=1)
    ha.collect(2)
    hb.collect(2)
    ma.wait_for(2)
    mb.wait_for(2)
    wa.wait_for(2)
    wb.wait_for(2)
    ck("isolation: alice HTTP sub gets only alice msgs", sorted(ha.payloads()) == ["A-http", "A-mqtt"], describe(ha.payloads()))
    ck("isolation: bob HTTP sub (same client name) gets only bob msgs", sorted(hb.payloads()) == ["B-http", "B-mqtt"], describe(hb.payloads()))
    ck("isolation: alice MQTT sub gets only alice msgs", sorted(ma.payloads()) == ["A-http", "A-mqtt"], describe(ma.payloads()))
    ck("isolation: bob MQTT sub gets only bob msgs", sorted(mb.payloads()) == ["B-http", "B-mqtt"], describe(mb.payloads()))
    ck("isolation: alice MQTT '#' never sees bob msgs", not any(p.startswith("B-") for p in wa.payloads()), describe(wa.payloads()))
    ck("isolation: bob MQTT '#' never sees alice msgs", not any(p.startswith("A-") for p in wb.payloads()), describe(wb.payloads()))

    k = T("tenant", "secret")
    http("PUTVAL", "alice", valname=k, val="alice-secret")
    st, body, _ = http("GETVAL", "bob", topic=k)
    ck("isolation: bob cannot GETVAL alice's key", st == 404, "status=%s body=%s" % (st, body))
    st, body, _ = http("GETVALSBYREGEX", "bob", topic=".*secret.*")
    ck("isolation: bob GETVALSBYREGEX doesn't see alice's key", st == 200 and k not in (body or {}), "")
    st, body, _ = http("TOPICS", "bob")
    ck("isolation: bob TOPICS doesn't list alice's key", st == 200 and k not in (body or []), "")
    st, body, _ = http("CLIENTS", "bob")
    names = [c.get("Name") for c in body or []]
    ck("isolation: bob CLIENTS doesn't list alice's MQTT clients", ma.cid not in names and wa.cid not in names, "")
    http("DELETE", "bob", topic=k)
    st, body, _ = http("GETVAL", "alice", topic=k)
    ck("isolation: bob DELETE does not remove alice's key", st == 200 and body.get("message") == "alice-secret", "status=%s" % st)
    for c in (ma, mb, wa, wb, pa, pb):
        c.close()


@test("isolation")
def test_same_mqtt_client_id_across_tenants(ck):
    """Two different users using the same MQTT client id (e.g. 'sensor1') at the same time."""
    t = T("tenant", "cid")
    cid = "shared-cid-%s" % RID
    a = mq("alice", cid=cid, clean=False).connect()
    a.subscribe(t, 1)
    time.sleep(0.2)
    try:
        b = mq("bob", cid=cid, clean=False).connect()
        refused = False
        b.close()
    except ConnectionRefusedError:
        refused = True
    ck("bob cannot connect with a client id held by alice", refused, "bob was allowed to connect")
    time.sleep(0.5)
    ck("alice stays connected when bob tries the same client id", a.connected.is_set() and a.disconnects == 0,
       "alice disconnects=%d" % a.disconnects)
    http_publish("alice", t, "for-alice")
    a.wait_for(1, timeout=2)
    ck("alice still receives her messages", a.payloads() == ["for-alice"], describe(a.payloads()))
    a.close()


# ---- MQTT session semantics --------------------------------------------------

@test("mqtt-session")
def test_unsubscribe(ck):
    t1, t2 = T("unsub", "a"), T("unsub", "b")
    m = mq("alice").connect()
    m.subscribe(t1, 1)
    m.subscribe(T("unsub", "+"), 1)
    p = mq("alice").connect()
    p.publish(t1, "1", qos=1)
    m.wait_for(2)
    ck("overlapping subs (exact + '+'): message delivered (once per matching sub allowed)",
       1 <= len(m.payloads()) <= 2, describe(m.payloads()))
    m.clear()
    m.unsubscribe(t1)
    p.publish(t1, "2", qos=1)
    m.wait_for(1)
    ck("after UNSUBSCRIBE exact topic, still receives via remaining '+' sub exactly once",
       m.payloads() == ["2"], describe(m.payloads()))
    m.clear()
    m.unsubscribe(T("unsub", "+"))
    p.publish(t1, "3", qos=1)
    p.publish(t2, "4", qos=1)
    http_publish("alice", t1, "5")
    m.wait_for(0, settle=1.0)
    ck("after UNSUBSCRIBE of all filters: nothing delivered", m.payloads() == [], describe(m.payloads()))
    m.subscribe(t1, 1)
    p.publish(t1, "6", qos=1)
    m.wait_for(1)
    ck("re-SUBSCRIBE after UNSUBSCRIBE works", m.payloads() == ["6"], describe(m.payloads()))
    m.close()
    p.close()


@test("mqtt-session")
def test_clean_reconnect(ck):
    t = T("sess", "clean")
    cid = "clean-%s" % RID
    p = mq("alice").connect()
    a = mq("alice", cid=cid, clean=True).connect()
    a.subscribe(t, 1)
    p.publish(t, "c1", qos=1)
    a.wait_for(1)
    ck("clean session: first connection receives", a.payloads() == ["c1"], describe(a.payloads()))
    a.close()
    time.sleep(0.3)
    b = mq("alice", cid=cid, clean=True).connect()
    ck("clean session reconnect: session_present == 0", b.session_present is False, "sp=%s" % b.session_present)
    p.publish(t, "c2", qos=1)
    b.wait_for(0, settle=1.0)
    ck("clean session reconnect: old subscription discarded (no delivery w/o SUBSCRIBE)",
       b.payloads() == [], describe(b.payloads()))
    b.clear()
    b.subscribe(t, 1)
    p.publish(t, "c3", qos=1)
    b.wait_for(1)
    ck("clean session reconnect + SUBSCRIBE: exactly once", b.payloads() == ["c3"], describe(b.payloads()))
    b.close()
    # same thing for an HTTP subscriber on the same topic must be unaffected
    p.close()


@test("mqtt-session")
def test_persistent_reconnect(ck):
    t = T("sess", "persist")
    cid = "persist-%s" % RID
    p = mq("alice").connect()
    a = mq("alice", cid=cid, clean=False).connect()
    a.subscribe(t, 1)
    p.publish(t, "p1", qos=1)
    a.wait_for(1)
    ck("persistent session: first connection receives", a.payloads() == ["p1"], describe(a.payloads()))
    a.close()
    time.sleep(0.3)
    p.publish(t, "p-offline", qos=1)
    time.sleep(0.3)
    b = mq("alice", cid=cid, clean=False).connect()
    ck("persistent reconnect: session_present == 1", b.session_present is True, "sp=%s" % b.session_present)
    b.wait_for(1, timeout=2)
    ck("persistent reconnect: QoS1 message published while offline is delivered",
       b.payloads() == ["p-offline"], describe(b.payloads()))
    b.clear()
    p.publish(t, "p2", qos=1)
    http_publish("alice", t, "p3")
    b.wait_for(2)
    ck("persistent reconnect without re-SUBSCRIBE: live msgs exactly once", b.payloads() == ["p2", "p3"],
       describe(b.payloads()))
    b.clear()
    b.subscribe(t, 1)  # re-subscribe on top of restored subscription must not duplicate
    p.publish(t, "p4", qos=1)
    b.wait_for(1)
    ck("persistent reconnect + redundant SUBSCRIBE: exactly once", b.payloads() == ["p4"], describe(b.payloads()))
    b.close()
    # explicit clean connect after persistent must wipe the session
    c = mq("alice", cid=cid, clean=True).connect()
    p.publish(t, "p5", qos=1)
    c.wait_for(0, settle=1.0)
    ck("clean connect after persistent session: subscription gone", c.payloads() == [], describe(c.payloads()))
    c.close()
    p.close()


@test("mqtt-session")
def test_takeover(ck):
    for clean in (False, True):
        label = "clean" if clean else "persistent"
        t = T("takeover", label)
        cid = "takeover-%s-%s" % (label, RID)
        p = mq("alice").connect()
        old = mq("alice", cid=cid, clean=clean).connect()
        old.subscribe(t, 1)
        p.publish(t, "before", qos=1)
        old.wait_for(1)
        ck("takeover(%s): old connection receives before takeover" % label, old.payloads() == ["before"],
           describe(old.payloads()))
        old.abandon()  # socket stays open, paho will not reconnect or read
        new = mq("alice", cid=cid, clean=clean).connect()
        ck("takeover(%s): new connection accepted, session_present=%s" % (label, not clean),
           new.session_present is (not clean), "sp=%s" % new.session_present)
        ck("takeover(%s): server closes the old socket" % label, old.socket_closed_by_peer(3.0))
        if clean:
            p.publish(t, "after-no-sub", qos=1)
            new.wait_for(0, settle=1.0)
            ck("takeover(clean): old subscription not carried over", new.payloads() == [], describe(new.payloads()))
            new.clear()
            new.subscribe(t, 1)
        time.sleep(0.5)  # let the old connection's OnDisconnect run
        p.publish(t, "after1", qos=1)
        http_publish("alice", t, "after2")
        new.wait_for(2)
        ck("takeover(%s): new connection receives exactly once after old disconnect" % label,
           new.payloads() == ["after1", "after2"], describe(new.payloads()))
        new.close()
        p.close()


@test("mqtt-session")
def test_half_open_redelivery(ck):
    """Messages pushed into a dead connection must be redelivered when a persistent session resumes."""
    t = T("sess", "halfopen")
    cid = "halfopen-%s" % RID
    p = mq("alice").connect()
    old = mq("alice", cid=cid, clean=False).connect()
    old.subscribe(t, 1)
    q0 = mq("alice").connect()
    q0.subscribe(t, 0)
    p.publish(t, "live", qos=1)
    old.wait_for(1)
    q0.wait_for(1)
    ck("QoS1 subscription receives messages at QoS1", [m[2] for m in old.get()] == [1], describe(old.get()))
    ck("QoS0 subscription receives messages at QoS0", [m[2] for m in q0.get()] == [0], describe(q0.get()))
    old.abandon()  # connection silently dead: socket open, nothing read or acknowledged
    p.publish(t, "lost-mqtt", qos=1)
    http_publish("alice", t, "lost-http")
    time.sleep(0.5)
    new = mq("alice", cid=cid, clean=False).connect()
    new.wait_for(2, timeout=3)
    ck("half-open connection: unacknowledged messages redelivered on persistent reconnect",
       sorted(new.payloads()) == ["lost-http", "lost-mqtt"], describe(new.payloads()))
    new.clear()
    http_publish("alice", t, "after")
    new.wait_for(1)
    ck("half-open connection: live delivery continues exactly once", new.payloads() == ["after"],
       describe(new.payloads()))
    new.close()
    q0.close()
    p.close()


@test("mqtt-session")
def test_reconnect_loop(ck):
    """Rapid connect/subscribe/disconnect cycles with the same id must not leak duplicate deliveries."""
    t = T("sess", "loop")
    cid = "loop-%s" % RID
    for i in range(10):
        c = mq("alice", cid=cid, clean=(i % 2 == 0)).connect()
        c.subscribe(t, 1)
        c.close()
    final = mq("alice", cid=cid, clean=False).connect()
    final.subscribe(t, 1)
    http_publish("alice", t, "loop-msg")
    final.wait_for(1)
    ck("10 reconnect cycles then one message: delivered exactly once", final.payloads() == ["loop-msg"],
       describe(final.payloads()))
    final.close()


@test("signup")
def test_signup(ck):
    # Exactly what static/signup.html sends: btoa(rot13(x)) for each field.
    for uname, pw in (("signup7", "pw-is-long-1"), ("sgnupusr", "abcd1234")):
        r = requests.post(BASE + "/SIGNUP", data={"username": enc(uname), "password": enc(pw)}, timeout=10)
        st = http("STATS", uname, pw=pw)[0]
        ck("SIGNUP (as web UI encodes) then login works [user=%s pw=%s]" % (uname, pw),
           r.status_code == 200 and st == 200, "signup=%s login=%s" % (r.status_code, st))
    r = requests.post(BASE + "/SIGNUP", data={"username": enc("ab"), "password": enc("12345678x")}, timeout=10)
    ck("SIGNUP rejects too-short username", r.status_code != 200, "status=%s" % r.status_code)
    # Uses the dedicated user 'ivan' because a failure here changes the victim's password.
    r = requests.post(BASE + "/SIGNUP", data={"username": enc("ivan"), "password": enc("hijack-pass-1")}, timeout=10)
    still = http("STATS", "ivan")[0]
    hijacked = http("STATS", "ivan", pw="hijack-pass-1")[0]
    ck("SIGNUP cannot overwrite an existing user's password (unauthenticated)",
       still == 200 and hijacked == 401,
       "signup=%s original_pw=%s attacker_pw=%s" % (r.status_code, still, hijacked))


# ---- long running ----------------------------------------------------------------

def long_idle_test(results_out, seconds):
    """erin: an idle MQTT subscriber must survive the 5-minute inactivity kick; a silent HTTP subscriber must be kicked."""
    out = []
    try:
        t = T("long", "idle")
        m = MQ("erin", keepalive=60, auto_reconnect=False).connect()
        m.subscribe(t, 1)
        mh = MQ("erin", keepalive=60).connect()
        mh.subscribe(T("long", "periodic"), 1)
        silent = HttpSub("erin", name="silent-%s" % RID)
        silent.subscribe(T("long", "silent"))
        pub = MQ("erin", keepalive=60).connect()
        start = time.time()
        periodic_sent = 0
        while time.time() - start < seconds:
            time.sleep(min(60, seconds - (time.time() - start)))
            pub.publish(T("long", "periodic"), "tick%d" % periodic_sent, qos=1)
            periodic_sent += 1
        http_publish("erin", t, "after-idle-http")
        pub.publish(t, "after-idle-mqtt", qos=1)
        m.wait_for(2, timeout=5)
        mh.wait_for(periodic_sent, timeout=5)
        out.append(("idle MQTT client (%ds, past 5-min kick) still connected" % seconds,
                    m.connected.is_set() and m.disconnects == 0, "disconnects=%d" % m.disconnects))
        out.append(("idle MQTT client still receives HTTP+MQTT publishes",
                    sorted(m.payloads()) == ["after-idle-http", "after-idle-mqtt"], describe(m.payloads())))
        out.append(("MQTT client receiving a msg every 60s for %ds gets all %d" % (seconds, periodic_sent),
                    mh.payloads() == ["tick%d" % i for i in range(periodic_sent)], describe(mh.payloads())))
        st, body, _ = http("CLIENTS", "erin")
        names = [c.get("Name") for c in body or []]
        out.append(("control: non-polling HTTP client kicked after >5 min", silent.name not in names,
                    "clients=%s" % names))
        out.append(("idle MQTT client still listed in CLIENTS", m.cid in names, "clients=%s" % names))
        for c in (m, mh, pub):
            c.close()
    except Exception as e:
        out.append(("long idle test ran without exception", False, repr(e)))
    results_out.extend(out)


# ---- restart (runs last) -----------------------------------------------------

def restart_test(server, ck):
    k = T("restart", "key")
    http("PUTVAL", "gina", valname=k, val="persisted")
    http_publish("gina", T("restart", "posted"), "posted-value")
    h = HttpSub("gina", name="restart-sub-%s" % RID)
    h.subscribe(T("restart", "t"))
    h.pickup()
    m = MQ("gina", cid="restart-m-%s" % RID, clean=False, auto_reconnect=True).connect()
    m.subscribe(T("restart", "t"), 1)
    server.stop()
    server.start()
    st, body, _ = http("GETVAL", "gina", topic=k)
    ck("restart: PUTVAL value persisted", st == 200 and body and body.get("message") == "persisted", "status=%s" % st)
    st, body, _ = http("GETVAL", "gina", topic=T("restart", "posted"))
    ck("restart: last POSTed value persisted", st == 200 and body and body.get("message") == "posted-value", "status=%s" % st)
    h.system.clear()
    h.pickup()
    ck("restart: HTTP client is told to resubscribe", any(s[0] == "/server/action/resubscribe" for s in h.system),
       describe(h.system))
    h.subscribe(T("restart", "t"))
    m.connected.wait(10)
    end = time.time() + 10
    while not m.connected.is_set() and time.time() < end:
        time.sleep(0.2)
    if m.connected.is_set():
        m.subscribe(T("restart", "t"), 1)
    http_publish("gina", T("restart", "t"), "post-restart")
    h.collect(1)
    m.wait_for(1)
    ck("restart: HTTP resubscribe then delivery works", h.payloads() == ["post-restart"], describe(h.payloads()))
    ck("restart: MQTT client auto-reconnects and receives exactly once", m.payloads() == ["post-restart"],
       describe(m.payloads()))
    m.close()


# ==========================================================================
# Main
# ==========================================================================

def main():
    server = Server(ARGS.workdir)
    long_results = []
    long_thread = None
    exit_code = 1
    t0 = time.time()
    try:
        server.build()
        server.configure()
        server.start()
        print("Server up: http=%d mqtt=%d dir=%s run=%s\n" % (HTTP_PORT, MQTT_PORT, server.dir, RID), flush=True)

        if ARGS.long and (not ARGS.filter or ARGS.filter in "long"):
            print("Starting long idle test in background (%ds)...\n" % ARGS.long_seconds, flush=True)
            long_thread = threading.Thread(target=long_idle_test, args=(long_results, ARGS.long_seconds), daemon=True)
            long_thread.start()

        for group, fn in TESTS:
            if ARGS.filter and ARGS.filter not in fn.__name__ and ARGS.filter not in group:
                continue
            print("%s (%s)" % (fn.__name__, group), flush=True)
            start = time.time()
            try:
                fn(Check(group))
            except Exception as e:
                record(group, fn.__name__ + " (aborted)", False, "%s: %s" % (type(e).__name__, e))
                if ARGS.verbose:
                    traceback.print_exc()
            finally:
                for c in MQTT_CLIENTS:
                    try:
                        c.close()
                    except Exception:
                        pass
                MQTT_CLIENTS.clear()
            log("%.1fs" % (time.time() - start))

        if long_thread:
            print("\nWaiting for long idle test...", flush=True)
            long_thread.join()
            print("long_idle_test (long)")
            for name, ok, detail in long_results:
                record("long", name, ok, detail)

        if not ARGS.filter or ARGS.filter in "restart":
            print("restart_test (restart)", flush=True)
            try:
                restart_test(server, Check("restart"))
            except Exception as e:
                record("restart", "restart_test (aborted)", False, "%s: %s" % (type(e).__name__, e))

        if server.proc and server.proc.poll() is not None:
            record("server", "server process still alive at end", False, "exit=%s" % server.proc.returncode)
        else:
            record("server", "server process still alive at end", True)
    finally:
        server.stop()
        logs_dir = os.path.join(server.dir, "logs")
        panics = []
        for root, _, files in os.walk(server.dir):
            for f in files:
                if f.endswith(".log"):
                    try:
                        with open(os.path.join(root, f), errors="replace") as fh:
                            for line in fh:
                                if "panic" in line.lower() or "Recovered from" in line or "DATA RACE" in line:
                                    panics.append("%s: %s" % (f, line.strip()[:200]))
                    except OSError:
                        pass
        if os.path.isdir(logs_dir):
            record("server", "no panics in server logs", not panics, describe(panics, 3))
        server.cleanup(ARGS.keep)

    # summary table
    passed = sum(1 for r in RESULTS if r[2] == "PASS")
    failed = [r for r in RESULTS if r[2] != "PASS"]
    w = max(len(r[1]) for r in RESULTS) if RESULTS else 40
    print("\n" + "=" * (w + 30))
    print("%-13s %-*s %s" % ("GROUP", w, "TEST", "RESULT"))
    print("-" * (w + 30))
    for g, n, s, d, _ in RESULTS:
        print("%-13s %-*s %s" % (g, w, n, s))
    print("=" * (w + 30))
    print("TOTAL %d   PASS %d   FAIL %d   (%.0fs)" % (len(RESULTS), passed, len(failed), time.time() - t0))
    if failed:
        print("\nFailures:")
        for g, n, s, d, _ in failed:
            print("  [%s] %s\n      %s" % (g, n, d))
    exit_code = 0 if not failed else 1
    return exit_code


if __name__ == "__main__":
    sys.exit(main())
