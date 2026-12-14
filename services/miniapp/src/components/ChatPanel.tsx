// ChatPanel — TODO1-D MiniApp full chat/members/admin/DM
// (Parvati webapp chat client). Talks to POST /api/chat/<op>
// (gateway-authenticated, proxied to the core TDLib session).
import { useCallback, useEffect, useState } from "react";

type ChatMessage = {
  message_id: number;
  from_user_id: number;
  date: number;
  text: string;
};
type Member = { user_id: number; status: string };

export type ChatApi = (
  op: string,
  body: Record<string, unknown>,
) => Promise<{ data?: Record<string, unknown> }>;

export default function ChatPanel({ chat }: { chat: ChatApi }) {
  const [chatId, setChatId] = useState("");
  const [messages, setMessages] = useState<ChatMessage[]>([]);
  const [members, setMembers] = useState<Member[]>([]);
  const [draft, setDraft] = useState("");
  const [dmTo, setDmTo] = useState("");
  const [error, setError] = useState("");
  const [busy, setBusy] = useState(false);

  const cid = Number(chatId);
  const valid = chatId.trim() !== "" && Number.isFinite(cid) && cid !== 0;

  const run = useCallback(
    async (fn: () => Promise<void>) => {
      setBusy(true);
      setError("");
      try {
        await fn();
      } catch (e) {
        setError(e instanceof Error ? e.message : String(e));
      } finally {
        setBusy(false);
      }
    },
    [],
  );

  const refresh = useCallback(() => {
    if (!valid) return;
    void run(async () => {
      const out = await chat("history", { chat_id: cid, limit: 50 });
      setMessages(
        ((out.data?.messages as ChatMessage[]) ?? []).filter(
          (m) => m.text,
        ),
      );
      const all = (out.data?.messages as ChatMessage[]) ?? [];
      const last = all[all.length - 1];
      if (last) {
        await chat("read", { chat_id: cid, message_id: last.message_id });
      }
    });
  }, [chat, cid, run, valid]);

  useEffect(() => {
    if (!valid) return;
    const t = window.setInterval(refresh, 15000);
    return () => window.clearInterval(t);
  }, [refresh, valid]);

  return (
    <section className="glass card">
      <h2>Group chat</h2>
      <div className="chip-row">
        <input
          value={chatId}
          onChange={(e) => setChatId(e.target.value)}
          placeholder="Chat ID (e.g. -1001234567890)"
          inputMode="numeric"
        />
        <button className="chip" disabled={!valid || busy} onClick={refresh}>
          Load
        </button>
        <button
          className="chip"
          disabled={!valid || busy}
          onClick={() =>
            run(async () => {
              const out = await chat("members", { chat_id: cid, limit: 100 });
              setMembers((out.data?.members as Member[]) ?? []);
            })
          }
        >
          Members
        </button>
      </div>
      {error && <p className="muted small">{error}</p>}
      <div className="stack">
        {messages.map((m) => (
          <div key={m.message_id} className="list-row">
            <span className="grow">
              <span className="muted small">{m.from_user_id}: </span>
              {m.text}
            </span>
            <button
              className="chip"
              disabled={busy}
              onClick={() =>
                run(async () => {
                  await chat("react", {
                    chat_id: cid,
                    message_id: m.message_id,
                    emoji: "❤️",
                  });
                })
              }
            >
              ❤️
            </button>
            <button
              className="chip"
              disabled={busy}
              onClick={() =>
                run(async () => {
                  await chat("delete", {
                    chat_id: cid,
                    message_id: m.message_id,
                  });
                  refresh();
                })
              }
            >
              Delete
            </button>
          </div>
        ))}
      </div>
      {members.length > 0 && (
        <div className="stack">
          {members.map((m) => (
            <div key={m.user_id} className="list-row">
              <span className="grow">
                {m.user_id}{" "}
                <span className="muted small">
                  {m.status.replace("chatMemberStatus", "")}
                </span>
              </span>
              <button
                className="chip"
                disabled={busy}
                onClick={() =>
                  run(async () => {
                    await chat("ban", {
                      chat_id: cid,
                      target_user_id: m.user_id,
                    });
                  })
                }
              >
                Ban
              </button>
              <button
                className="chip"
                disabled={busy}
                onClick={() =>
                  run(async () => {
                    await chat("unban", {
                      chat_id: cid,
                      target_user_id: m.user_id,
                    });
                  })
                }
              >
                Unban
              </button>
            </div>
          ))}
        </div>
      )}
      <div className="chip-row">
        <input
          value={draft}
          onChange={(e) => setDraft(e.target.value)}
          placeholder="Message…"
        />
        <button
          className="chip"
          disabled={!valid || busy || !draft.trim()}
          onClick={() =>
            run(async () => {
              await chat("send", { chat_id: cid, text: draft });
              setDraft("");
              refresh();
            })
          }
        >
          Send
        </button>
      </div>
      <div className="chip-row">
        <input
          value={dmTo}
          onChange={(e) => setDmTo(e.target.value)}
          placeholder="DM user ID"
          inputMode="numeric"
        />
        <button
          className="chip"
          disabled={busy || !draft.trim() || !Number(dmTo)}
          onClick={() =>
            run(async () => {
              await chat("dm", { to_user_id: Number(dmTo), text: draft });
              setDraft("");
            })
          }
        >
          Send DM
        </button>
      </div>
    </section>
  );
}
