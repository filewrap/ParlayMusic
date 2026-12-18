"""Policy & playback code paths, with only locally generated audio."""
import json
import os
from pathlib import Path
import sys
import tempfile
import unittest
import wave
from unittest.mock import patch

sys.path.insert(0, str(Path(__file__).resolve().parents[1]))
from audio.fetch import fetch_any, cleanup_wav
from compass.store import CompassStore


class AuthorizedAudioTests(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        self.addCleanup(self.tmp.cleanup)
        self.root = Path(self.tmp.name)
        self.env = patch.dict(os.environ, {"PARLAY_ML_AUTHORIZED_AUDIO_DIR": str(self.root)})
        self.env.start()
        self.addCleanup(self.env.stop)
        self.entry = {"id":"youtube:abcdefghijk","title":"My demo","artist":"A","file":"clip.wav","authorized_for_ml":True}
        with wave.open(str(self.root / "clip.wav"), "wb") as out:
            out.setparams((1,2,8000,0,"NONE","not compressed"))
            out.writeframes(b"\x00\x00"*8000)
        self.manifest(self.entry)

    def manifest(self,*entries):
        (self.root/"manifest.json").write_text(json.dumps(entries))

    def test_complete_local_flow_never_reads_cookies_or_removes_original(self):
        with patch("socket.create_connection",side_effect=AssertionError), patch("subprocess.run",side_effect=AssertionError):
            wav,prov=fetch_any("abcdefghijk",workdir=str(self.root))
            self.assertEqual(prov["source"],"authorized-local-wav")
            self.assertEqual(prov["clip_secs"],1)
            self.assertTrue(Path(wav).is_file())
            cleanup_wav(wav)
            self.assertTrue((self.root/"clip.wav").is_file())
            self.assertFalse(Path(wav).exists())

    def test_no_fallback_on_missing_ambiguous_or_unlicensed(self):
        self.assertEqual(fetch_any("wrong",title="My demo"),(None,{}))
        self.manifest(self.entry,{**self.entry,"id":"other"})
        self.assertEqual(fetch_any(title="My demo",artist="A"),(None,{}))
        self.manifest({**self.entry,"authorized_for_ml":False})
        self.assertEqual(fetch_any("abcdefghijk"),(None,{}))
        self.manifest({**self.entry,"file":"../clip.wav"})
        self.assertEqual(fetch_any("abcdefghijk"),(None,{}))
        (self.root/"other.wav").symlink_to(self.root/"clip.wav")
        self.manifest({**self.entry,"file":"other.wav"})
        self.assertEqual(fetch_any("abcdefghijk"),(None,{}))

    def test_historical_chart_rows_do_not_reenter_training(self):
        store=CompassStore(self.root/"ml.sqlite")
        for id,source in (("own","owned"),("old","youtube_data_api_v3_music_chart")):
            store.ingest_track(id,"title","artist","",[],source,"test fixture")
            with store.connect() as db:
                db.execute("INSERT INTO events VALUES (?,?,?,?,?,?)",(id,"listener",id,"play","{}",1))
        songs,events=store.training_rows()
        self.assertEqual([t["track_id"] for t in songs],["own"])
        self.assertEqual([e["track_id"] for e in events],["own"])
        with store.connect() as db:self.assertEqual(db.execute("SELECT COUNT(*) FROM tracks").fetchone()[0],2)

if __name__=="__main__": unittest.main()
