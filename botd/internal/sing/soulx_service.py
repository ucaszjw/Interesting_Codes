#!/usr/bin/env python3
"""Tiny HTTP wrapper around SoulX-Singer score-conditioned inference.

The bot process runs on Windows; WSL2 forwards 127.0.0.1 into the distro, so
the bot just POSTs syllables to http://127.0.0.1:9898/render and gets a wav
back. Keeping the model call out of a per-request wsl.exe spawn also avoids the
Wsl/E_ACCESSDENIED errors we hit when a Go child tried to launch wsl.exe.

Run: nohup <svs-venv-python> ~/svs-service/service.py > ~/svs-service/service.log 2>&1 &
"""
import json
import os
import shutil
import subprocess
import sys
import tempfile
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

BASE = os.path.dirname(os.path.abspath(__file__))
CFG_PATH = os.path.join(BASE, "config.json")


def midi_hz(midi):
    return 440.0 * (2.0 ** ((midi - 69) / 12.0))


def load_cfg():
    with open(CFG_PATH, encoding="utf-8") as fh:
        return json.load(fh)


def build_target(syllables):
    toks = []
    total = 0
    for s in syllables:
        ch = str(s.get("ch", "")).strip()
        if not ch:
            continue
        ms = max(30, int(s.get("ms", 0)))
        toks.append({"ch": ch, "midi": int(s["midi"]), "ms": ms, "py": s.get("py", "")})
        total += ms
    if not toks:
        raise ValueError("no syllables")
    duration, text, phoneme, pitch, ntype, f0 = [], [], [], [], [], []
    for t in toks:
        duration.append("%.3f" % (t["ms"] / 1000.0))
        text.append(t["ch"])
        phoneme.append("zh_" + t["py"])
        pitch.append(str(t["midi"]))
        ntype.append("2")
        f0.extend([midi_hz(t["midi"])] * int(round(t["ms"] * 0.28)))
    expected = int(round(total * 0.28))
    if len(f0) < expected:
        f0.extend([f0[-1]] * (expected - len(f0)))
    else:
        f0 = f0[:expected]
    return [{
        "index": "vocal_0_%d" % total,
        "language": "Mandarin",
        "time": [0, total],
        "duration": " ".join(duration),
        "text": " ".join(text),
        "phoneme": " ".join(phoneme),
        "note_pitch": " ".join(pitch),
        "note_type": " ".join(ntype),
        "f0": " ".join("%.2f" % v for v in f0),
    }]


def render(syllables):
    cfg = load_cfg()
    # pinyin mapping must run inside the SoulX venv: import here so the server
    # starts even on machines without pypinyin (it fails per request instead).
    from pypinyin import lazy_pinyin, Style

    mapped = []
    for s in syllables:
        ch = str(s.get("ch", "")).strip()
        if not ch:
            continue
        py = lazy_pinyin(ch, style=Style.TONE3, neutral_tone_with_five=True)[0]
        mapped.append({"ch": ch, "midi": int(s["midi"]), "ms": int(s["ms"]), "py": py})
    target = build_target(mapped)

    work = tempfile.mkdtemp(prefix="svs-")
    try:
        target_path = os.path.join(work, "target.json")
        with open(target_path, "w", encoding="utf-8") as fh:
            json.dump(target, fh, ensure_ascii=False)
        cmd = [
            cfg["python"], "cli/inference.py",
            "--device", cfg.get("device", "cuda"),
            "--control", "score",
            "--model_path", cfg["model"],
            "--prompt_wav_path", cfg["prompt_wav"],
            "--prompt_metadata_path", cfg["prompt_meta"],
            "--target_metadata_path", target_path,
            "--phoneset_path", cfg["phoneset"],
            "--save_dir", work,
        ]
        env = dict(os.environ)
        env["PYTHONPATH"] = cfg["source"]
        res = subprocess.run(cmd, cwd=cfg["source"], env=env, capture_output=True, text=True)
        if res.returncode != 0:
            raise RuntimeError((res.stderr or res.stdout or "")[-1500:])
        wav = os.path.join(work, "generated.wav")
        with open(wav, "rb") as fh:
            return fh.read()
    finally:
        shutil.rmtree(work, ignore_errors=True)


class Handler(BaseHTTPRequestHandler):
    protocol_version = "HTTP/1.1"

    def log_message(self, fmt, *args):
        sys.stderr.write("%s - %s\n" % (self.address_string(), fmt % args))

    def do_GET(self):
        if self.path == "/health":
            self._send(200, b'{"ok":true}', "application/json")
        else:
            self._send(404, b'{"error":"not found"}', "application/json")

    def do_POST(self):
        if self.path != "/render":
            self._send(404, b'{"error":"not found"}', "application/json")
            return
        try:
            length = int(self.headers.get("Content-Length", "0"))
            body = self.rfile.read(length)
            req = json.loads(body.decode("utf-8"))
            wav = render(req.get("syllables", []))
            self._send(200, wav, "audio/wav")
        except Exception as exc:  # noqa: BLE001 - surface the reason to the bot
            msg = json.dumps({"error": str(exc)[-1500:]}, ensure_ascii=False).encode("utf-8")
            self._send(500, msg, "application/json")

    def _send(self, code, body, ctype):
        self.send_response(code)
        self.send_header("Content-Type", ctype)
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)


def main():
    cfg = load_cfg()
    port = int(cfg.get("port", 9898))
    srv = ThreadingHTTPServer(("127.0.0.1", port), Handler)
    sys.stderr.write("soulx service listening on 127.0.0.1:%d\n" % port)
    srv.serve_forever()


if __name__ == "__main__":
    main()
