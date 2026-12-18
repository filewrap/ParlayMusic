import type { Snapshot } from "./types";

// Never let a delayed action or snapshot roll the room back, or move
// the user between rooms. A connection epoch is still needed for A→B→A.
export function acceptSnapshot(roomId: string, latest: Snapshot | null, next: Snapshot) {
  if (!next || next.id !== roomId || !Number.isSafeInteger(next.revision)) return latest;
  return latest?.id === roomId && latest.revision > next.revision ? latest : next;
}

export function roomFrame(data: unknown):
  | { type: "snapshot"; snapshot: Snapshot }
  | { type: "presence"; players: import("./types").Presence[] }
  | null {
  if (typeof data !== "string") return null;
  try {
    const frame = JSON.parse(data);
    if (frame?.type === "snapshot" && frame.snapshot?.playback &&
        Array.isArray(frame.snapshot.playback.queue) && Array.isArray(frame.snapshot.members))
      return frame;
    if (frame?.type === "presence" && Array.isArray(frame.players)) return frame;
  } catch {
    // Ignore malformed/control frames without tearing down the valid socket.
  }
  return null;
}
