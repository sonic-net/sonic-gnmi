import argparse
import os
import pathlib
import re


PURE_CONSTRAINT = re.compile(
    r"^[ \t]*//(?:go:build[ \t]+|[ \t]*\+build[ \t]+).*pure", re.MULTILINE
)


def main():
    parser = argparse.ArgumentParser(description="Check pure Go package boundaries.")
    parser.add_argument("command", choices=("list-packages", "check-tags"))
    parser.add_argument(
        "--root", type=pathlib.Path,
        default=os.environ.get("BUILD_WORKSPACE_DIRECTORY", "."),
    )
    parser.add_argument("--roots", nargs="*", default=("internal", "pkg", "cmd"))
    args = parser.parse_args()
    files = sorted({
        path.relative_to(args.root)
        for name in args.roots
        for path in (args.root / name).rglob("*.go")
        if path.is_file() and not path.is_symlink()
    })
    if args.command == "list-packages":
        for package in sorted({path.parent.as_posix() for path in files} - {"cmd/telemetry"}):
            print(package)
        return 0

    print("Checking pure build-tag placement...")
    for path in files:
        if not PURE_CONSTRAINT.search((args.root / path).read_text(encoding="utf-8")):
            continue
        if (len(path.parts) == 4 and path.parts[:2] == ("internal", "adaptors")
                and path.name.startswith("provider_")):
            continue
        print(f"Pure build tag is outside a direct internal adaptor provider: {path}")
        return 1
    print("Pure build-tag placement is clean.")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
