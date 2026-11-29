#!/usr/bin/env bash
set -euo pipefail
suite=tools/demo-recording
python3 "$suite/test_app_run.py"
python3 "$suite/test_app_writer.py"
python3 "$suite/test_publish_recording.py"
