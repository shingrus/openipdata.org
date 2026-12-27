"""Command line: openipdata download | lookup."""

from __future__ import annotations

import argparse
import json
import sys
from typing import List, Optional

from . import OpenIPDataError, download, lookup


def main(argv: Optional[List[str]] = None) -> int:
    parser = argparse.ArgumentParser(prog="openipdata")
    commands = parser.add_subparsers(dest="command", required=True)
    get = commands.add_parser("download", help="download the database files (default: both)")
    get.add_argument("--geo", action="store_true")
    get.add_argument("--asn", action="store_true")
    get.add_argument("--force", action="store_true", help="download even when current or unchecked")
    find = commands.add_parser("lookup", help="look an address up in the downloaded files")
    find.add_argument("ip")
    for command in (get, find):
        command.add_argument("--dir")
    args = parser.parse_args(argv)
    try:
        if args.command == "download":
            which = [kind for kind in ("geo", "asn") if getattr(args, kind)] or ["geo", "asn"]
            result = download(args.dir, which, force=args.force, on_warning=lambda m: print(f"warning: {m}", file=sys.stderr))
            for item in result.values():
                if item["updated"]:
                    state = "downloaded, sha256 verified" if item["verified"] else "downloaded, not verified"
                else:
                    state = "up to date" if item["verified"] else "kept, not verified"
                print(f"{item['path']}: {state}")
        else:
            print(json.dumps(lookup(args.ip, args.dir), indent=2, ensure_ascii=False))
    except (OpenIPDataError, OSError, ValueError) as err:
        print(f"openipdata: {err}", file=sys.stderr)
        return 1
    return 0


if __name__ == "__main__":
    sys.exit(main())
