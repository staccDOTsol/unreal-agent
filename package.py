#!/usr/bin/env python3
"""Create a reproducible NotiHub Spoon archive with the Python standard library."""
import argparse
import hashlib
import io
from pathlib import Path
import re
import stat
import tempfile
import unicodedata
from urllib.parse import urlsplit
from zipfile import ZIP_STORED, ZipFile, ZipInfo


SPOON = "NotiHub.spoon"
FILES = ("init.lua", "hud.html", "README.md")
MAX_BYTES = 1024 * 1024
PUBLIC_HOSTS = {"hammerspoon.org", "www.hammerspoon.org", "github.com", "raw.githubusercontent.com"}
VERSION = re.compile(r'^M\.version[ \t]*=[ \t]*"(\d{1,6}\.\d{1,6}\.\d{1,6})"[ \t]*$', re.M | re.ASCII)

# Conservative release checks, not a substitute for reviewing the three inputs.
RESTRICTED = {
    "personal path": r"/(?:Users|home|private|Volumes)/|[a-z]:\\Users\\|~/(?!\.hammerspoon\b)",
    "local host": r"\b(?:localhost|(?:mac|node|host|server|desktop)[_-]?\d+)\b"
                  r"|\.(?:local|lan|internal|home|corp|ts\.net)\b",
    "network address": r"(?<![\w.])(?!(?:127\.0\.0\.1:8484)(?![\w.:]))(?:\d{1,3}\.){3}\d{1,3}\b"
                       r"|(?<![\w:])(?:[0-9a-f]{0,4}:){2,}[0-9a-f]{0,4}(?![\w:])",
    "external adapter": r"\b(?:dofile|loadfile|require)\s*[(\"']|\b(?:os\.execute|io\.popen|hs\.task)\b"
                        r"|\b[\w-]+[_-](?:adapter|alerts|probe|bridge|watcher)\b"
                        r"|\b(?!init\.lua\b)[\w-]+\.(?:lua|py|sh|jsonl)\b",
    "credential": r"-----BEGIN [^-]*(?:KEY|CERTIFICATE)-----|\b(?:ssh-(?:rsa|ed25519)|bearer)\s+\S+"
                  r"|\b(?:gh[pousr]_|github_pat_|sk-|xox[abprs]-|AKIA)[\w-]{10,}"
                  r"|(?:authorization|api[_-]?key|private[_-]?key|access[_-]?key|password|passwd|"
                  r"secret|token|seed[_-]?phrase|mnemonic|cookie)[\"']?\s*[:=]",
    "identifier or payload": r"[a-z0-9]{32,}|[a-z0-9_+/=-]{64,}|(?<![\w.+-])[\w.+-]+@[\w.-]+\.\w+"
                             r"|\b[a-f0-9]{8}(?:-[a-f0-9]{4}){3}-[a-f0-9]{12}\b",
    "media": r"\bdata:[\w.+/-]*[;,]|<(?:img|audio|video|object|embed)\b"
             r"|\.(?:jpe?g|png|gif|webp|heic|mp[34]|mov|wav|m4[av]|pdf)\b",
}


def check_text(name, raw):
    text = raw.decode("utf-8")
    if not text.strip() or any(unicodedata.category(ch) == "Cc" and ch not in "\t\r\n" for ch in text):
        raise ValueError(f"{name} must contain plain text")
    for category, pattern in RESTRICTED.items():
        if re.search(pattern, text, re.IGNORECASE | re.ASCII):
            raise ValueError(f"{name} contains a possible {category}")
    for url in re.findall(r'''(?<![a-z0-9+.-])[a-z][a-z0-9+.-]*://[^\s<>"'`)]*''', text, re.I):
        parsed = urlsplit(url)
        if parsed.scheme == "https" and parsed.netloc.lower() in PUBLIC_HOSTS:
            continue
        if parsed.scheme == "http" and parsed.netloc == "127.0.0.1:8484":
            continue
        raise ValueError(f"{name} contains an unapproved URL")
    return text


def build(source):
    if source.is_symlink() or not source.is_dir():
        raise ValueError("Expected a regular Spoon directory")
    if {entry.name for entry in source.iterdir()} != set(FILES):
        raise ValueError("The Spoon directory must contain only " + ", ".join(FILES))
    buf = io.BytesIO()
    with ZipFile(buf, "w", compression=ZIP_STORED) as archive:
        for name in FILES:
            path = source / name
            info = path.lstat()
            if not stat.S_ISREG(info.st_mode) or info.st_size > MAX_BYTES:
                raise ValueError(f"{name} must be a regular file of at most 1 MiB")
            data = path.read_bytes()
            text = check_text(name, data)
            if name == "init.lua":
                versions = VERSION.findall(text)
                if len(versions) != 1 or len(re.findall(r"\bM\.version\s*=(?!=)", text)) != 1:
                    raise ValueError('Expected one M.version = "major.minor.patch" line in init.lua')
                version = versions[0]
            entry = ZipInfo(f"{SPOON}/{name}", (1980, 1, 1, 0, 0, 0))
            entry.create_system = 3
            entry.external_attr = (stat.S_IFREG | 0o644) << 16
            entry.compress_type = ZIP_STORED
            archive.writestr(entry, data)
    return version, buf.getvalue()


def package(root, output):
    source = root / SPOON
    version, payload = build(source)
    base = "NotiHub-" + version
    name = base + ".spoon.zip"
    checksum = base + ".sha256"
    line = f"{hashlib.sha256(payload).hexdigest()}  {name}\n"
    if output.is_symlink() or output.resolve().is_relative_to(source.resolve()):
        raise ValueError("Choose an output directory outside the Spoon")
    output.mkdir(parents=True, exist_ok=True)
    for target in (output / name, output / checksum):
        if target.is_symlink() or (target.exists() and not target.is_file()):
            raise ValueError("Output targets must be regular files")
    with tempfile.TemporaryDirectory(dir=output) as tmp:
        stage = Path(tmp)
        (stage / name).write_bytes(payload)
        (stage / checksum).write_bytes(line.encode("ascii"))
        for file in (name, checksum):
            (stage / file).replace(output / file)
    return line


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--output", type=Path, required=True, help="destination directory")
    args = parser.parse_args()
    try:
        print(package(Path(__file__).resolve().parent, args.output), end="")
    except OSError:
        parser.error("Cannot read the Spoon or write the release files")
    except UnicodeError:
        parser.error("Expected UTF-8 text")
    except ValueError as exc:
        parser.error(str(exc))
