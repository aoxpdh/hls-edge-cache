"""Run the bundled HLS clip and edge on loopback without Docker."""

import argparse
from functools import partial
from http.server import SimpleHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path
import os
import subprocess
import tempfile
import threading


class MediaHandler(SimpleHTTPRequestHandler):
    extensions_map = {**SimpleHTTPRequestHandler.extensions_map,
                      '.m3u8': 'application/vnd.apple.mpegurl', '.m4s': 'video/iso.segment', '.mp4': 'video/mp4'}


def main():
    root = Path(__file__).resolve().parents[1]
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('--media-root', type=Path, default=root / 'media')
    parser.add_argument('--port', type=int, default=18242)
    parser.add_argument('--policy', choices=('lru', 'startup-reserved', 'startup+init-reserved'),
                        default='startup-reserved')
    args = parser.parse_args()
    if not (args.media_root / 'hls/charge/v1/720p/index.m3u8').is_file():
        parser.error('media-root must contain hls/charge/v1/720p/index.m3u8')
    if not (root / 'web/assets/hls.min.js').is_file():
        parser.error('bundled hls.js is missing from web/assets')

    with tempfile.TemporaryDirectory(prefix='hls-edge-demo-') as folder:
        binary = Path(folder) / 'edge'
        subprocess.run(['go', 'build', '-o', str(binary), '.'], cwd=root, check=True)
        handler = partial(MediaHandler, directory=str(args.media_root.resolve()))
        with ThreadingHTTPServer(('127.0.0.1', 0), handler) as origin:
            worker = threading.Thread(target=origin.serve_forever, daemon=True)
            worker.start()
            env = dict(os.environ, ORIGIN_URL=f'http://127.0.0.1:{origin.server_port}',
                       LISTEN_ADDR=f'127.0.0.1:{args.port}', WEB_ROOT=str(root / 'web'), CACHE_POLICY=args.policy)
            print(f'Demo: http://127.0.0.1:{args.port}/  |  policy: {args.policy}', flush=True)
            edge = subprocess.Popen([str(binary)], cwd=root, env=env)
            try:
                return edge.wait()
            except KeyboardInterrupt:
                return 0
            finally:
                if edge.poll() is None:
                    edge.terminate()
                    edge.wait(timeout=10)
                origin.shutdown()
                worker.join()


if __name__ == '__main__':
    raise SystemExit(main())
