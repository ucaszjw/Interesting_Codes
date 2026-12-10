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
import time

_TRACE = os.environ.get("DS_TRACE")


def trace(msg):
    if not _TRACE:
        return
    try:
        with open(_TRACE, "a", encoding="utf-8") as fh:
            fh.write(f"{time.strftime('%H:%M:%S')} {msg}\n")
    except OSError:
        pass


trace("boot")
if _TRACE:
    import faulthandler
    faulthandler.dump_traceback_later(20, repeat=True)
sys.path.insert(0, os.getcwd())

import numpy as np  # noqa: E402
from scipy.io import wavfile  # noqa: E402

from infer import Infer  # noqa: E402
from utils.hparams import set_hparams, hparams  # noqa: E402

trace("imports done")

REAL_STDOUT = sys.stdout


def main():
    trace("reading stdin")
    req = json.loads(sys.stdin.buffer.read().decode("utf-8"))
    trace("stdin ok")
    with contextlib.redirect_stdout(sys.stderr):
        set_hparams(os.path.join(os.getcwd(), "model", "config.yaml"))
        trace("hparams ok")
        if req.get("steps"):
            hparams["K_step"] = int(req["steps"])
        trace("creating Infer")
        sess = Infer(hparams)
        trace("Infer ready")
        wav = sess.infer_once({
            "text": req["lyrics"],
            "notes": req["notes"],
            "notes_duration": req["durations"],
        })
        trace("infer done")
        # utils.audio imports matplotlib, which hangs under Go's CreateProcess
        # on Windows (pythoncom CoInitializeEx E_ACCESSDENIED); write directly.
        samples = np.asarray(wav, dtype=np.float32).squeeze()
        wavfile.write(req["out"], hparams["audio_sample_rate"], (samples * 32767).astype(np.int16))
        trace("saved")
    # onnxruntime DirectML teardown can hang for minutes on Windows; exit hard.
    print(json.dumps({"ok": True}), file=REAL_STDOUT)
    sys.stdout.flush()
    os._exit(0)


if __name__ == "__main__":
    try:
        main()
    except Exception as exc:  # noqa: BLE001
        print(json.dumps({"ok": False, "error": str(exc)}), file=REAL_STDOUT)
        sys.stdout.flush()
        os._exit(1)
