"""One-shot DiffSinger ONNX worker.

Reads a JSON request from stdin, renders one song and writes a wav file.
Invoked by internal/sing.DiffSinger; exits after every song so the bot keeps
no model memory while idle. All model chatter goes to stderr so stdout stays
a single JSON response.
"""
import contextlib
import json
import os
import sys

sys.path.insert(0, os.getcwd())

from infer import Infer  # noqa: E402
from utils.hparams import set_hparams, hparams  # noqa: E402
from utils.audio import save_wav  # noqa: E402

REAL_STDOUT = sys.stdout


def main():
    req = json.loads(sys.stdin.buffer.read().decode("utf-8"))
    with contextlib.redirect_stdout(sys.stderr):
        set_hparams(os.path.join(os.getcwd(), "model", "config.yaml"))
        if req.get("steps"):
            hparams["K_step"] = int(req["steps"])
        sess = Infer(hparams)
        wav = sess.infer_once({
            "text": req["lyrics"],
            "notes": req["notes"],
            "notes_duration": req["durations"],
        })
        save_wav(wav, req["out"], hparams["audio_sample_rate"])
    print(json.dumps({"ok": True}), file=REAL_STDOUT)


if __name__ == "__main__":
    try:
        main()
    except Exception as exc:  # noqa: BLE001
        print(json.dumps({"ok": False, "error": str(exc)}), file=REAL_STDOUT)
        sys.exit(1)
