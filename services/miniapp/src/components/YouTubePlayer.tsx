// Ported from Parlay web/components/youtube-player.tsx:
// personal-room local playback following the authoritative
// timeline (consent-gated unmute, local volume, 2.5 s seek sync).
import { useEffect, useRef, useState } from "react";
import { Volume2, VolumeX } from "lucide-react";
import type { Snapshot, YouTubePlayer } from "../lib/types";
import { authoritativePosition, shouldSeek } from "../lib/timeline";

export default function YouTubePlayerView({
  playback,
}: {
  playback: Snapshot["playback"];
}) {
  const host = useRef<HTMLDivElement>(null);
  const player = useRef<YouTubePlayer | null>(null);
  const [consented, setConsented] = useState(false);
  const [muted, setMuted] = useState(true);
  const [volume, setVolume] = useState(55);
  const videoId = playback.track?.youtube_id;
  const playbackRef = useRef(playback);
  playbackRef.current = playback;

  useEffect(() => {
    if (!videoId || !host.current) return;
    let disposed = false;
    const create = () => {
      if (disposed || !host.current || !window.YT) return;
      player.current?.destroy();
      player.current = new window.YT.Player(host.current, {
        width: "100%",
        height: "100%",
        videoId,
        playerVars: { playsinline: 1, controls: 1, rel: 0 },
        events: {
          onReady: () => {
            player.current?.mute();
            player.current?.seekTo(authoritativePosition(playbackRef.current), true);
          },
        },
      });
    };
    if (window.YT) create();
    else {
      const existing = document.querySelector("script[data-youtube-api]");
      if (!existing) {
        const script = document.createElement("script");
        script.src = "https://www.youtube.com/iframe_api";
        script.dataset.youtubeApi = "true";
        document.head.appendChild(script);
      }
      const prior = window.onYouTubeIframeAPIReady;
      window.onYouTubeIframeAPIReady = () => {
        prior?.();
        create();
      };
    }
    return () => {
      disposed = true;
      player.current?.destroy();
      player.current = null;
    };
  }, [videoId]);

  useEffect(() => {
    const interval = window.setInterval(() => {
      if (!player.current || !consented) return;
      const target = authoritativePosition(playbackRef.current);
      if (shouldSeek(player.current.getCurrentTime(), target))
        player.current.seekTo(target, true);
      if (playbackRef.current.status === "playing") player.current.playVideo();
      else player.current.pauseVideo();
    }, 3000);
    return () => window.clearInterval(interval);
  }, [consented]);

  if (!playback.track)
    return <div className="yt-empty">The player will show the authoritative room track.</div>;
  if (!videoId)
    return (
      <div className="yt-empty">
        <div>
          <p className="yt-empty-title">Preview unavailable</p>
          <a href={playback.track.source_url} target="_blank" rel="noreferrer">
            Open the supported source
          </a>
          <p className="muted small">
            Parlay does not simulate playback for unsupported sources.
          </p>
        </div>
      </div>
    );
  return (
    <div className="yt-shell">
      <div ref={host} className="yt-host" />
      {!consented && (
        <button
          className="yt-consent"
          onClick={() => {
            setConsented(true);
            player.current?.playVideo();
          }}
        >
          <span>
            <strong>Tap to play on this device</strong>
            <span className="muted">
              The visible YouTube player follows the room timeline.
            </span>
          </span>
        </button>
      )}
      <div className="yt-volume">
        <button
          aria-label={muted ? "Unmute local player" : "Mute local player"}
          onClick={() => {
            const next = !muted;
            setMuted(next);
            if (next) player.current?.mute();
            else player.current?.unMute();
          }}
        >
          {muted ? <VolumeX size={18} /> : <Volume2 size={18} />}
        </button>
        <input
          aria-label="Local volume"
          type="range"
          min="0"
          max="100"
          value={volume}
          onChange={(e) => {
            const next = Number(e.target.value);
            setVolume(next);
            player.current?.setVolume(next);
          }}
        />
      </div>
    </div>
  );
}
