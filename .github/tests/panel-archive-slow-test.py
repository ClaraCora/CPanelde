"""Run the production downloader against a throttled, interrupted loopback TLS connection.

Example: python3 .github/tests/panel-archive-slow-test.py /path/to/corade-offline-linux.tar.gz
The default rate and cut reproduce the Hangzhou transfer. Use --bytes-per-second 0
to skip throttling during development. No release assets are fetched or installed.
"""

import argparse
import hashlib
import http.server
import os
from pathlib import Path
import ssl
import subprocess
import tempfile
import threading
import time


def compare_files(left, right):
    def digest(path):
        value = hashlib.sha256()
        with path.open("rb") as file:
            while chunk := file.read(1024 * 1024):
                value.update(chunk)
        return value.hexdigest()

    if digest(left) != digest(right):
        raise RuntimeError("resumed download differs from the input archive")


def handler_for(archive, cut, rate, requests):
    length = archive.stat().st_size

    class InterruptedArchive(http.server.BaseHTTPRequestHandler):
        def do_GET(self):
            if self.path != "/corade-offline-linux.tar.gz":
                self.send_error(404)
                return
            received_range = self.headers.get("Range")
            if received_range is None and not requests:
                status, start, end = 200, 0, cut
            elif received_range == f"bytes={cut}-" and len(requests) == 1:
                status, start, end = 206, cut, length
            else:
                self.send_error(416, "request did not resume from the interrupted offset")
                return
            self.send_response(status)
            self.send_header("Accept-Ranges", "bytes")
            self.send_header("Content-Length", str(length - start))
            if status == 206:
                self.send_header("Content-Range", f"bytes {start}-{length - 1}/{length}")
            self.end_headers()

            began = time.monotonic()
            count = 0
            with archive.open("rb") as file:
                file.seek(start)
                while count < end - start:
                    chunk = file.read(min(16384, end - start - count))
                    if not chunk:
                        raise OSError("archive changed while serving it")
                    if rate:
                        due = began + (count + len(chunk)) / rate
                        time.sleep(max(0, due - time.monotonic()))
                    self.wfile.write(chunk)
                    count += len(chunk)
            requests.append((status, start, count))
            print(f"HTTP {status}, range={received_range}, sent={count} B, "
                  f"elapsed={time.monotonic() - began:.2f} s", flush=True)
            self.close_connection = True

    return InterruptedArchive


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("archive", type=Path)
    parser.add_argument("--cut-at", type=int, default=42904952)
    parser.add_argument("--bytes-per-second", type=int, default=164 * 1024)
    args = parser.parse_args()
    length = args.archive.stat().st_size
    if not 0 < args.cut_at < length or args.bytes_per_second < 0:
        parser.error("cut must be inside the archive and rate must be nonnegative")

    script = (Path(__file__).resolve().parents[2] / "install.sh").read_text()
    _, begin, tail = script.partition("# BEGIN panel archive downloader\n")
    download, end, _ = tail.partition("# END panel archive downloader\n")
    if not begin or not end:
        raise RuntimeError("standalone installer lacks the marked archive downloader")
    with tempfile.TemporaryDirectory(prefix="corade-slow-") as tmp:
        tmp = Path(tmp)
        cert, key = tmp / "test-ca.pem", tmp / "test-key.pem"
        subprocess.run(["openssl", "req", "-x509", "-newkey", "rsa:2048", "-nodes",
                        "-days", "1", "-subj", "/CN=127.0.0.1",
                        "-addext", "subjectAltName=IP:127.0.0.1", "-keyout", key,
                        "-out", cert], check=True, capture_output=True)
        tls = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
        tls.load_cert_chain(cert, key)
        requests = []
        handler = handler_for(args.archive.resolve(), args.cut_at, args.bytes_per_second, requests)
        with http.server.HTTPServer(("127.0.0.1", 0), handler) as server:
            server.socket = tls.wrap_socket(server.socket, server_side=True)
            thread = threading.Thread(target=server.serve_forever, daemon=True)
            thread.start()
            try:
                url = f"https://127.0.0.1:{server.server_port}/corade-offline-linux.tar.gz"
                out = tmp / "bundle.tar.gz"
                timeout = 120 + (length // args.bytes_per_second if args.bytes_per_second else 0)
                env = dict(os.environ, CURL_CA_BUNDLE=str(cert), NO_PROXY="127.0.0.1",
                           no_proxy="127.0.0.1")
                subprocess.run(["sh", "-eu", "-c", download + '\ndownload_panel_archive "$@"',
                                "test", url, out, str(int(time.time() + timeout))],
                               cwd=tmp, env=env, timeout=timeout + 5, check=True)
            finally:
                server.shutdown()
                thread.join()

        expected = [(200, 0, args.cut_at), (206, args.cut_at, length - args.cut_at)]
        if requests != expected:
            raise RuntimeError(f"unexpected transfer sequence: {requests}")
        compare_files(args.archive, out)
        print(f"Verified {length} B over TLS, zero duplicate bytes")


if __name__ == "__main__":
    main()
