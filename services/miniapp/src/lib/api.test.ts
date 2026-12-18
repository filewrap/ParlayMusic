import { afterEach, describe, expect, it, vi } from "vitest";
import { client, parseResponse, quietHour, roomCandidate, trackQuery } from "./api";

afterEach(() => vi.restoreAllMocks());

describe("room selection", () => {
  it("prefers the server-validated start parameter", () => {
    Object.defineProperty(globalThis, "window", { value: { location: { search: "?room=fallback" } }, configurable: true });
    expect(roomCandidate("signed-room")).toBe("signed-room");
  });
  it("uses URL room only as an admission-neutral candidate", () => {
    Object.defineProperty(globalThis, "window", { value: { location: { search: "?room=fallback" } }, configurable: true });
    expect(roomCandidate(null)).toBe("fallback");
  });
});

describe("backend wire compatibility", () => {
  it("reads structured backend errors and stale snapshots", async () => {
    const snapshot = { id: "room", revision: 3 };
    const response = new Response(JSON.stringify({ error: { code: "stale_revision", message: "Refresh", snapshot } }), { status: 409 });
    await expect(parseResponse(response)).rejects.toMatchObject({ status: 409, code: "stale_revision", snapshot });
  });
  it("sends snapshot-free re-entry with revision zero and accepts pending", async () => {
    const fetchMock = vi.spyOn(globalThis, "fetch").mockResolvedValue(new Response(JSON.stringify({ status: "pending" }), { status: 200 }));
    await expect(client("token").requestReentry("room/id")).resolves.toEqual({ status: "pending" });
    const [, request] = fetchMock.mock.calls[0]!;
    expect(JSON.parse(String(request?.body))).toMatchObject({ expected_revision: 0, action: "request_reentry", payload: {} });
  });
  it("converts HTML time inputs to backend hour integers", () => {
    expect(quietHour("22:00")).toBe(22);
    expect(quietHour("08:30")).toBe(8);
    expect(quietHour("")).toBeNull();
  });
});

describe("exact-id queue query", () => {
  it("prefers youtube_id over source_url and title", () => {
    expect(trackQuery({ id: "x", title: "Song", source_url: "https://example.com/s", youtube_id: "dQw4w9WgXcQ" }))
      .toBe("https://www.youtube.com/watch?v=dQw4w9WgXcQ");
  });
  it("falls back to source_url, then id, then title", () => {
    expect(trackQuery({ id: "x", title: "Song", source_url: "https://example.com/s" })).toBe("https://example.com/s");
    expect(trackQuery({ id: "netease:1", title: "Song", source_url: "" })).toBe("netease:1");
    expect(trackQuery({ id: "", title: "Song", source_url: "" })).toBe("Song");
  });
});

describe("same-origin Telegram launch", () => {
  it("disables API overrides in production even for localhost", async () => {
    const { devApiOrigin } = await import("./api");
    expect(devApiOrigin("?api=http://localhost:8081", false)).toBe("");
    expect(devApiOrigin("?api=https://other.invalid", false)).toBe("");
  });
  it("only permits bare loopback origins in development", async () => {
    const { devApiOrigin } = await import("./api");
    expect(devApiOrigin("?api=http://127.0.0.1:8081", true)).toBe("http://127.0.0.1:8081");
    expect(devApiOrigin("?api=http://127.0.0.1:8081/api", true)).toBe("");
    expect(devApiOrigin("?api=https://127.0.0.1.other.invalid", true)).toBe("");
  });
  it("handles a non-JSON failure response without crashing the error path", async () => {
    await expect(parseResponse(new Response("temporarily unavailable", { status: 503 })))
      .rejects.toMatchObject({ status: 503 });
  });
});
