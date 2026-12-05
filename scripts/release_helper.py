"""Helpers for scripts/release.sh.

pack OUTPUT FOLDER NAME=PATH...
    Writes a .zip or .tar.gz (chosen by OUTPUT's extension) holding each
    PATH as FOLDER/NAME. The entry named "repinit" is marked executable;
    macOS Archive Utility restores that bit from a zip made on Unix, which
    is what lets a double-click in Finder run the program. Timestamps come
    from SOURCE_DATE_EPOCH, so the same inputs give the same archive.

has-signature PATH
    Exits non-zero unless PATH is a 64-bit Mach-O file with a code
    signature load command.
"""

import gzip
import io
import os
import stat
import struct
import sys
import tarfile
import time
import zipfile

LC_CODE_SIGNATURE = 0x1D
MH_MAGIC_64 = 0xFEEDFACF


def entries(args):
    for a in args:
        name, path = a.split("=", 1)
        mode = 0o755 if name == "repinit" else 0o644
        with open(path, "rb") as f:
            yield name, f.read(), mode


def pack(output, folder, args):
    epoch = int(os.environ.get("SOURCE_DATE_EPOCH", "315532800"))
    files = list(entries(args))
    if output.endswith(".zip"):
        stamp = time.gmtime(max(epoch, 315532800))[:6]
        with zipfile.ZipFile(output, "w") as z:
            for name, data, mode in files:
                info = zipfile.ZipInfo(f"{folder}/{name}", date_time=stamp)
                info.create_system = 3  # Unix, so the mode bits are honoured
                info.external_attr = (stat.S_IFREG | mode) << 16
                info.compress_type = zipfile.ZIP_DEFLATED
                z.writestr(info, data)
    elif output.endswith(".tar.gz"):
        with open(output, "wb") as raw:
            with gzip.GzipFile(filename="", mode="wb", fileobj=raw, mtime=epoch) as gz:
                with tarfile.open(fileobj=gz, mode="w", format=tarfile.PAX_FORMAT) as tar:
                    for name, data, mode in files:
                        info = tarfile.TarInfo(f"{folder}/{name}")
                        info.size = len(data)
                        info.mode = mode
                        info.mtime = epoch
                        info.uid = info.gid = 0
                        info.uname = info.gname = ""
                        tar.addfile(info, io.BytesIO(data))
    else:
        sys.exit(f"pack: unknown archive type for {output}")


def has_signature(path):
    with open(path, "rb") as f:
        data = f.read()
    magic, _, _, _, ncmds, _, _, _ = struct.unpack_from("<IiiIIIII", data, 0)
    if magic != MH_MAGIC_64:
        sys.exit(f"{path}: not a 64-bit Mach-O file")
    off = 32
    for _ in range(ncmds):
        cmd, size = struct.unpack_from("<II", data, off)
        if cmd == LC_CODE_SIGNATURE:
            print(f"  {path}: has a code signature")
            return
        off += size
    sys.exit(f"{path}: no code signature; macOS on Apple silicon will not run it")


def main():
    if len(sys.argv) >= 4 and sys.argv[1] == "pack":
        pack(sys.argv[2], sys.argv[3], sys.argv[4:])
    elif len(sys.argv) == 3 and sys.argv[1] == "has-signature":
        has_signature(sys.argv[2])
    else:
        sys.exit(__doc__)


if __name__ == "__main__":
    main()
