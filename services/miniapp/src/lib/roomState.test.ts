import { describe, expect, it } from "vitest";
import { acceptSnapshot, roomFrame } from "./roomState";
import type { Snapshot } from "./types";

const snap = (id: string, revision: number) => ({
  id, revision, playback: { queue: [] }, members: [],
}) as unknown as Snapshot;
describe("room socket state", () => {
  it("rejects a valid snapshot from a room that was left", () => {
    const now = snap("B", 1);
    expect(acceptSnapshot("B", now, snap("A", 10))).toBe(now);
  });
  it("keeps a newer revision when the action response arrives late", () => {
    const now = snap("A", 9);
    expect(acceptSnapshot("A", now, snap("A", 8))).toBe(now);
    expect(acceptSnapshot("A", now, snap("A", 10))?.revision).toBe(10);
  });
  it("allows freshly anchored positions in the same revision", () => {
    const now = snap("A", 9);
    const next = snap("A", 9);
    expect(acceptSnapshot("A", now, next)).toBe(next);
  });
  it("ignores malformed frames and decodes known frame types", () => {
    expect(roomFrame("{invalid")).toBeNull();
    expect(roomFrame('{"type":"snapshot","snapshot":null}')).toBeNull();
    expect(roomFrame('{"type":"presence","players":null}')).toBeNull();
    const frame = { type: "snapshot", snapshot: snap("A", 9) };
    expect(roomFrame(JSON.stringify(frame))).toEqual(frame);
    expect(roomFrame('{"type":"presence","players":[]}')).toEqual({ type: "presence", players: [] });
  });
});
