"""Offline policy checks, including the process boundary used by Go."""
import json
import os
import subprocess
import sys
import unittest
from unittest.mock import patch
import yt_dlp_worker as w


class WorkerTests(unittest.TestCase):
    def test_blocked_inputs_never_open_files_or_load_extractors(self):
        for url in ("https://www.youtube.com/watch?v=abcdefghijk", "https://youtu.be/abcdefghijk",
                    "ytsearch1:song", "https://r1.googlevideo.com/videoplayback", "file:///cookies/file.txt"):
            with self.subTest(url=url), patch("builtins.open", side_effect=AssertionError):
                with self.assertRaises(w.PolicyError):
                    w._run("extract", {"url": url})

    def test_permitted_extractors_only(self):
        for url, expected in (("https://on.soundcloud.com/example", "soundcloud"),
                              ("scsearch2:music", "soundcloud"), ("https://www.tiktok.com/a", "tiktok")):
            self.assertEqual(w._provider(url), expected)
            opts = w._base_opts(expected)
            self.assertNotIn("cookiefile", opts)
            self.assertNotIn("generic", opts["allowed_extractors"])
            self.assertEqual(opts["retries"], 0)

    def test_wire_handles_denial_without_credentials_or_yt_dlp(self):
        inputs = [{"id":1, "method":"download_video", "params":{"url":"https://youtu.be/abcdefghijk"}},
                  {"id":2, "method":"extract","params":{"url":"ytsearch1:private-fixture"}},
                  {"id":3, "method":"ping"}]
        p = subprocess.run([sys.executable, os.path.join(os.path.dirname(__file__), "yt_dlp_worker.py")],
                           input="\n".join(map(json.dumps, inputs))+"\n", text=True, capture_output=True, check=True)
        results = [json.loads(line) for line in p.stdout.splitlines()]
        self.assertEqual([r.get("error",{}).get("code") for r in results], ["unsupported_source", "unsupported_source", None])
        self.assertTrue(results[2]["result"]["ok"])
        self.assertNotIn("private-fixture", p.stdout+p.stderr)

if __name__ == "__main__":
    unittest.main()
