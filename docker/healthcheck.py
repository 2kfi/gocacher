#!/usr/bin/env python3
"""Check that the public gateway and every bundled cache backend are ready."""

from __future__ import annotations

import sys
from concurrent.futures import ThreadPoolExecutor
from urllib.error import HTTPError, URLError
from urllib.request import Request, urlopen


CHECKS = (
    ("gateway", "http://127.0.0.1:8080/v2/"),
    ("apt-cacher-ng", "http://127.0.0.1:3142/acng-report.html"),
    ("devpi-server", "http://127.0.0.1:3141/+status"),
    ("devpi-web search", "http://127.0.0.1:3141/+search"),
    ("PyPI mirror", "http://127.0.0.1:3141/root/pypi/+simple/"),
    ("pacoloco", "http://127.0.0.1:9129/metrics"),
)


def check(name: str, url: str) -> None:
    request = Request(url, headers={"User-Agent": "gocahcer-healthcheck/1.0"})
    try:
        with urlopen(request, timeout=3) as response:
            if not 200 <= response.status < 400:
                raise RuntimeError(f"{name} returned HTTP {response.status}")
    except (HTTPError, URLError, TimeoutError, OSError) as exc:
        raise RuntimeError(f"{name} is not ready: {exc}") from exc


def main() -> int:
    failures = []
    with ThreadPoolExecutor(max_workers=len(CHECKS)) as pool:
        futures = [pool.submit(check, name, url) for name, url in CHECKS]
        for future in futures:
            try:
                future.result()
            except RuntimeError as exc:
                failures.append(str(exc))

    if failures:
        for failure in failures:
            print(f"unhealthy: {failure}", file=sys.stderr)
        return 1

    print("healthy: gateway and all cache backends are responding")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
