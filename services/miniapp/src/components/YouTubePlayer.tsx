import { useEffect, useRef, useState } from "react";
import { ExternalLink, RefreshCw } from "lucide-react";
import type { Snapshot, YouTubePlayer } from "../lib/types";
import { authoritativePosition } from "../lib/timeline";

let playerAPI: Promise<NonNullable<typeof window.YT>> | undefined;
function loadPlayerAPI() {
  if (window.YT?.Player) return Promise.resolve(window.YT);
  if (playerAPI) return playerAPI;
  playerAPI = new Promise((resolve, reject) => {
    const prior = window.onYouTubeIframeAPIReady;
    const script = document.createElement("script");
    script.src = "https://www.youtube.com/iframe_api";
    script.async = true;
    const clean = () => {
      window.clearTimeout(timeout);
      if (window.onYouTubeIframeAPIReady === ready) window.onYouTubeIframeAPIReady = prior;
    };
    const failed = () => {
      clean();
      script.remove();
      reject(new Error("The YouTube player could not load here."));
    };
    const timeout = window.setTimeout(failed, 12000);
    const ready = () => {
      clean();
      if (window.YT?.Player) resolve(window.YT);
      else reject(new Error("The YouTube player is unavailable here."));
      prior?.();
    };
    window.onYouTubeIframeAPIReady = ready;
    script.onerror = failed;
    document.head.appendChild(script);
  });
  return playerAPI;
}

export default function YouTubePlayerView({
  playback,
  connected,
}: {
  playback: Snapshot["playback"];
  connected: boolean;
}) {
  const track = playback.track;
  const videoId = /^[a-zA-Z0-9_-]{11}$/.test(track?.youtube_id || "") ? track?.youtube_id : undefined;
  if (videoId) {
    return <DevicePlayer videoId={videoId} playback={playback} connected={connected} />;
  }
  let source = "";
  try {
    const url = new URL(track?.source_url || "");
    if (["https:", "http:"].includes(url.protocol) && !url.username && !url.password) source = url.href;
  } catch { /* no valid public link */ }
  return <div className="local-player">
    <p>This track has no supported device preview.</p>
    {source && <a className="source-link" href={source} target="_blank" rel="noreferrer">Open the source <ExternalLink size={15} /></a>}
  </div>;
}

function DevicePlayer(props: { videoId: string; playback: Snapshot["playback"]; connected: boolean }) {
  const region = useRef<HTMLDivElement>(null);
  const [fits, setFits] = useState(false);
  useEffect(() => {
    const el = region.current;
    if (!el) return;
    const measure = () => setFits(el.clientWidth >= 200);
    measure();
    const observer = new ResizeObserver(measure);
    observer.observe(el);
    return () => observer.disconnect();
  }, []);
  return <div ref={region}>
    {fits ? <EmbeddedPlayer key={props.videoId} {...props} /> : <div className="local-player">
      <a className="source-link" href={`https://www.youtube.com/watch?v=${props.videoId}`} target="_blank" rel="noreferrer">
        Open in YouTube <ExternalLink size={15} />
      </a>
    </div>}
  </div>;
}

function EmbeddedPlayer({ videoId, playback, connected }: {
  videoId: string;
  playback: Snapshot["playback"];
  connected: boolean;
}) {
  const host = useRef<HTMLDivElement>(null);
  const player = useRef<YouTubePlayer | null>(null);
  const started = useRef(false);
  const visible = useRef(true);
  const available = useRef(true);
  const [status, setStatus] = useState<"loading" | "ready" | "blocked">("loading");
  const [error, setError] = useState("");
  const [canSync, setCanSync] = useState(false);

  useEffect(() => {
    const container = host.current;
    if (!container) return;
    let disposed = false;
    let readyTimer: number | undefined;
    let observer: IntersectionObserver | undefined;
    const suspend = () => {
      if (started.current && (!visible.current || document.hidden)) player.current?.pauseVideo();
    };
    document.addEventListener("visibilitychange", suspend);
    if ("IntersectionObserver" in window) {
      observer = new IntersectionObserver(([entry]) => {
        visible.current = Boolean(entry?.isIntersecting && entry.intersectionRatio >= .5);
        suspend();
      }, { threshold: [0, .5] });
      observer.observe(container);
    }
    const blocked = (message: string) => {
      if (disposed || !available.current) return;
      available.current = false;
      if (started.current) player.current?.pauseVideo();
      window.clearTimeout(readyTimer);
      setError(message);
      setStatus("blocked");
      setCanSync(false);
    };
    void loadPlayerAPI().then(({ Player, PlayerState }) => {
      if (disposed) return;
      // The IFrame API replaces this child, not the React-managed host.
      const target = document.createElement("div");
      container.replaceChildren(target);
      readyTimer = window.setTimeout(() => blocked("The YouTube player did not respond here."), 12000);
      player.current = new Player(target, {
        width: "100%",
        height: "100%",
        videoId,
        playerVars: { playsinline: 1, controls: 1, autoplay: 0, origin: window.location.origin },
        events: {
          onReady: () => {
            if (disposed || !available.current) return;
            window.clearTimeout(readyTimer);
            setStatus("ready");
          },
          onStateChange: ({ data }: { data: number }) => {
            if (disposed || !available.current || data !== PlayerState.PLAYING) return;
            started.current = true;
            setCanSync(true);
            suspend();
          },
          onError: ({ data }: { data: number }) => blocked(
            data === 101 || data === 150 ? "The owner turned off embedded playback for this video." :
            data === 100 ? "This video is unavailable or private." :
            data === 153 ? "YouTube could not verify this embedded browser." :
            "YouTube could not play this video here.",
          ),
          onAutoplayBlocked: () => {
            if (!disposed && available.current) setError("Use the Play control in the YouTube player.");
          },
        },
      });
    }).catch(() => blocked("The YouTube player could not load here."));
    return () => {
      disposed = true;
      window.clearTimeout(readyTimer);
      document.removeEventListener("visibilitychange", suspend);
      observer?.disconnect();
      player.current?.destroy();
      player.current = null;
      container.replaceChildren();
    };
  }, [videoId]);

  useEffect(() => {
    if ((!connected || playback.status !== "playing") && started.current)
      player.current?.pauseVideo();
  }, [connected, playback.status]);

  return <section className="local-player" aria-label="YouTube device player">
    <p className="muted small">Use YouTube’s Play control to start on this device. It does not start a Telegram voice chat.</p>
    <div ref={host} className="yt-embed" hidden={status === "blocked"} />
    {status === "loading" && <p className="muted small" role="status">Loading YouTube player…</p>}
    {error && <p role="status">{error}</p>}
    <div className="row local-actions">
      {status === "ready" && <button className="ghost" disabled={!connected || !canSync || playback.status !== "playing"}
        onClick={() => {
          if (visible.current && !document.hidden) player.current?.seekTo(authoritativePosition(playback), true);
        }}><RefreshCw size={15} /> Sync to live position</button>}
      <a className="source-link" href={`https://www.youtube.com/watch?v=${videoId}`} target="_blank" rel="noreferrer">
        Open in YouTube <ExternalLink size={15} />
      </a>
    </div>
  </section>;
}
