#!/usr/bin/env python3
"""Dev static server for the debug page.

Serves DIR at the server root with cache-busting headers. Plain `python3 -m
http.server` sends no Cache-Control, so a browser can keep a stale copy of the
page (the <meta http-equiv="Cache-Control"> tag inside the HTML is useless for
the initial fetch -- it only applies after the document is rendered). Adding
`Cache-Control: no-store` here means every navigation re-fetches the page.
"""
import functools
import http.server
import os
import sys


class NoCacheHandler(http.server.SimpleHTTPRequestHandler):
    def end_headers(self):
        # no-store: never reuse a cached copy, even for back/forward nav.
        self.send_header("Cache-Control", "no-store, max-age=0")
        self.send_header("Pragma", "no-cache")
        self.send_header("Expires", "0")
        super().end_headers()


def main():
    port = int(sys.argv[1]) if len(sys.argv) > 1 else 5441
    root = sys.argv[2] if len(sys.argv) > 2 else os.path.dirname(os.path.abspath(__file__))
    handler = functools.partial(NoCacheHandler, directory=root)
    print(f"serving {root} on 0.0.0.0:{port} (no-cache)", flush=True)
    http.server.ThreadingHTTPServer(("0.0.0.0", port), handler).serve_forever()


if __name__ == "__main__":
    main()