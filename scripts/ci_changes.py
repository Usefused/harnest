"""Emit CI selection outputs for the pure-Go Harnest repository."""

from __future__ import annotations

import os
from pathlib import Path


def main() -> None:
    """Enable core validation checks for all changes in the Go-native repo."""

    with Path(os.environ["GITHUB_OUTPUT"]).open("a", encoding="utf-8") as output:
        output.write("core=true\n")


if __name__ == "__main__":
    main()
