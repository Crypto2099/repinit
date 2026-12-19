#!/usr/bin/env bash
# Renders og.html to repinit-social.png (1280x640), the image uploaded as the
# repository's social preview. Needs Google Chrome and network access for the
# web fonts.
set -euo pipefail
here="$(cd "$(dirname "$0")" && pwd)"
out="$here/repinit-social.png"
google-chrome --headless=new --disable-gpu --hide-scrollbars \
  --force-device-scale-factor=1 --window-size=1280,640 \
  --virtual-time-budget=10000 \
  --screenshot="$out" "file://$here/og.html" 2>/dev/null
python3 - "$out" <<'EOF'
import os, sys
from PIL import Image
p = sys.argv[1]
w, h = Image.open(p).size
size = os.path.getsize(p)
print(f"{p}: {w}x{h}, {size} bytes")
if (w, h) != (1280, 640):
    sys.exit("wrong size: GitHub expects 1280x640")
if size >= 1_000_000:
    sys.exit("too large: GitHub requires under 1 MB")
EOF
