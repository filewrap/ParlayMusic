// dispatcher.hpp — command dispatcher.
//
// Port shape: anonx-cpp's CommandDispatcher (parse_command_and_args,
// dispatch table, per-chat rate limiter) + NoxBeats' full command surface
// (Bad/cmd/*.cpp, Bad/cmd/common.cpp): a route table with Scope + Perm,
// the alias map, the c-command map, the owner/sudo/auth/admin-mode model,
// clean mode / cmddelete, maintenance + blacklist gates, and the
// background clean-mode sweeper.
//
// Phase 2 (FINAL-ARCHITECTURE.md §9): the transport is the persistent
// UDS IpcClient — one unified backend, no engine fallback router, no
// /healthz pre-probes. All engine calls go through vcCall/vcGet, which
// post straight to the one backend. The core never touches ntgcalls or
// audio: voice ops (play/pause/resume/skip/seek/stop/mute/speed/bass)
// are backend actions, and voice joins arrive as duplex JoinRequests
// over UDS (onJoinRequest) that the core answers by running TDLib
// joinVideoChat on the shared assistant session (TdLibDualSession —
// never a second client on data/tdlib, which TDLib locks). Track
// transitions are backend-driven events (onBackendEvent), not a
// 5-second watcher. Sends go through the TelegramSender interface,
// implemented over the TDLib bot session (TdLibTelegramSender) — no
// Bot API HTTP traffic remains anywhere in the dispatcher. Rate
// limiting is the token-bucket RateLimiter (per-chat + per-user,
// from parlay.toml); denials are answered honestly, never silently
// dropped.
//
// Threading: the dispatcher runs on the main thread (handleMessage /
// handleCallback / handleInlineQuery are called from main's TDLib pump
// loop). The IpcClient's reader/worker threads must never call TDLib
// directly (TdLibClient::call/pollUpdate share unguarded state with
// main's pump): onBackendEvent and onJoinRequest only enqueue work,
// and the sweeper's deletes go through the same queue; main drains
// everything with processPendingWork() once per loop iteration.
#pragma once

#include <atomic>
#include <chrono>
#include <condition_variable>
#include <cstdint>
#include <functional>
#include <future>
#include <map>
#include <memory>
#include <mutex>
#include <optional>
#include <set>
#include <string>
#include <thread>
#include <vector>

#include "chat_authorization.hpp"
#include "config.hpp"
#include "ipc.hpp"
#include "rate_limiter.hpp"
#include "store.hpp"
#include "tdlib_client.hpp"
#include "tg_types.hpp"
#include "rich_ui.hpp"
#include "ui_texts.hpp"

namespace parlay {

// Forward declaration for the Rich Messages engine
// (rich_message.hpp). The sender interface only passes it by
// reference; dispatcher.cpp includes the full header.
namespace rich {
class RichMessage;
}  // namespace rich

// --- Telegram transport -----------------------------------------------------
// The dispatcher's only Telegram surface. The production implementation
// (TdLibTelegramSender, below) drives the TDLib bot session; tests
// substitute a recording fake. Method-for-method this mirrors the old
// TelegramApi surface the dispatcher used, minus the Bot API-only
// parts (getUpdates long-poll, getFilePath, exportChatInviteLink —
// gone with the Bot API client). Keyboards arrive as typed values,
// not Bot API reply_markup JSON: the sender builds the TDLib
// replyMarkup objects itself.
//
// Conventions (match the old client, so handlers need no rework):
//   * send* returning int64_t: the new message id, -1 + error_out on
//     failure. An empty InlineKeyboard means "no markup".
//   * editMessageText/editMessageCaption with an empty keyboard pass
//     null markup (TDLib: "pass null if none").
//   * editMessageReplyMarkup with an empty keyboard removes the
//     keyboard entirely.
//   * downloadFile resolves a TDLib remote file id (getRemoteFile +
//     synchronous downloadFile) and returns the local path in
//     saved_path_out. No 20 MB Bot API cap: TDLib downloads any size.
// One profile audio (TDLib getUserProfileAudios, port group B
// item 9 — TgMusicBot profile_audio.go).
struct ProfileAudio {
    std::string file_id;   // remote file id
    std::string title;
    std::string performer;
    std::string file_name;
    int64_t duration_sec = 0;
    int64_t size_bytes = 0;
};

class TelegramSender {
public:
    virtual ~TelegramSender() = default;

    // Plain-text send. Production: rich blocks (plainTextMessage)
    // with classic fallback. False + error_out on failure.
    virtual bool sendMessage(int64_t chat_id, const std::string& text,
                             std::string& error_out) = 0;
    // Plain-text send returning the new message id (-1 on failure).
    // Needed for clean-mode deletion scheduling (NoxBeats reply()).
    // Production sends it as a Rich Message (blocks source, valid
    // for bot and assistant) — the ~151 reply() sites are rich at
    // this seam, with a logged classic resend on rich failure.
    virtual int64_t sendMessageId(int64_t chat_id, const std::string& text,
                                  int64_t reply_to = 0,
                                  std::string* error_out = nullptr) = 0;
    // TRUE plain-text send: classic inputMessageText, formattedText
    // with NO entities, no Rich Message wrapper. Telegram only
    // animates a lone emoji when the message carries nothing else
    // (user order 2026-12-12) — the /play ack uses this seam.
    // Default falls back to sendMessageId (test fakes).
    virtual int64_t sendPlainTextId(int64_t chat_id,
                                    const std::string& text,
                                    int64_t reply_to = 0,
                                    std::string* error_out = nullptr) {
        return sendMessageId(chat_id, text, reply_to, error_out);
    }
    // HTML send with an optional inline keyboard. The text is sent
    // as a TDLib Rich Message (inputMessageRichMessage with a
    // richMessageSourceHtml source), so headings <h1>..<h6> and the
    // rest of the Rich HTML tag list are legal here — the classic
    // parseTextEntities path this used to take rejected them. All
    // Phase 9 UI text goes through this; user-derived text inside
    // must already be HTML-escaped (ui_texts::htmlEscape).
    virtual int64_t sendMessageHtml(int64_t chat_id, const std::string& text,
                                    const InlineKeyboard& kb,
                                    int64_t reply_to = 0,
                                    std::string* error_out = nullptr) = 0;
    // Rich Message send: a built parlay::rich::RichMessage (HTML or
    // Blocks source) + inline keyboard. classic_fallback is the
    // classic-HTML equivalent: on any rich build/send failure the
    // sender logs and resends classic, so a rich bug never eats a
    // message (DESIGN-UNIFY §4.4). The default implementation sends
    // the classic fallback via sendMessageHtml, so test fakes keep
    // recording readable text; TdLibTelegramSender (the only
    // production sender) implements the rich path for real.
    // Returns the new message id, -1 + error_out on failure.
    virtual int64_t sendRichMessage(
        int64_t chat_id, const rich::RichMessage& msg,
        const InlineKeyboard& kb, int64_t reply_to = 0,
        std::string* error_out = nullptr,
        const std::string& classic_fallback = "");
    // HTML send with a persistent reply keyboard. Like
    // sendMessageHtml, the text goes out as a Rich Message.
    virtual int64_t sendMessageReplyKb(int64_t chat_id,
                                       const std::string& text,
                                       const ReplyKeyboard& kb,
                                       int64_t reply_to = 0,
                                       std::string* error_out = nullptr) = 0;
    // HTML send removing any reply keyboard. Like sendMessageHtml,
    // the text goes out as a Rich Message.
    virtual int64_t sendMessageRemoveKb(int64_t chat_id,
                                        const std::string& text,
                                        int64_t reply_to = 0,
                                        std::string* error_out = nullptr) = 0;
    // Photo send. Captions cannot be Rich Messages in TDLib: a
    // caption with rich-only markup (headings/details/tables) goes
    // out as the closest rich equivalent (photo block + text
    // blocks); otherwise the classic HTML caption is kept (already
    // formattedText with entities) with headings downgraded on
    // retry. `photo` is a
    // TDLib remote file id (inputFileRemote) or a local file path
    // (inputFileLocal). A remote HTTP(S) URL is NOT valid: the
    // sender fails it honestly and the caller falls back to a text
    // card (sendNowPlayingCard).
    virtual int64_t sendPhoto(int64_t chat_id, const std::string& photo,
                              const std::string& caption,
                              const InlineKeyboard& kb,
                              std::string* error_out = nullptr) = 0;
    // Edit a message's text (Rich Message, like sendMessageHtml)
    // and/or its inline keyboard.
    virtual bool editMessageText(int64_t chat_id, int64_t message_id,
                                 const std::string& text,
                                 const InlineKeyboard& kb,
                                 std::string* error_out = nullptr) = 0;
    // Edit a message to a built RichMessage (photo block survives —
    // a text edit strips it, which ate the now-playing thumbnail
    // on seek refresh, 2026-12-11). Default: unsupported.
    virtual bool editRichMessage(int64_t, int64_t,
                                 const rich::RichMessage&,
                                 const InlineKeyboard&,
                                 std::string* error_out = nullptr) {
        if (error_out) *error_out = "editRichMessage unsupported";
        return false;
    }
    // Edit a photo message's caption (classic HTML formattedText)
    // and/or its keyboard.
    virtual bool editMessageCaption(int64_t chat_id, int64_t message_id,
                                    const std::string& caption,
                                    const InlineKeyboard& kb,
                                    std::string* error_out = nullptr) = 0;
    // Replace only the inline keyboard of a message (empty = drop it).
    virtual bool editMessageReplyMarkup(int64_t chat_id, int64_t message_id,
                                        const InlineKeyboard& kb,
                                        std::string* error_out = nullptr) = 0;
    // answerCallbackQuery: the toast/alert after a button tap. text
    // empty = silent ack. show_alert=true pops the alert dialog.
    virtual bool answerCallbackQuery(const std::string& callback_query_id,
                                     const std::string& text, bool show_alert,
                                     int cache_time_sec = 0,
                                     std::string* error_out = nullptr) = 0;
    // answerInlineQuery: `results` are the Bot API-shaped
    // InlineQueryResult objects the dispatcher builds (inlineTrackResult
    // / inlineArticleResult); the sender translates them to TDLib
    // inputInlineQueryResult values (audio_url is a native TDLib field,
    // so URL audio results survive the translation).
    virtual bool answerInlineQuery(const std::string& inline_query_id,
                                   const Json& results, int cache_time_sec,
                                   const std::string& switch_pm_text,
                                   const std::string& switch_pm_parameter,
                                   std::string* error_out = nullptr) = 0;
    // Personal variant (TODO1-B inline cache_time): is_personal
    // results (np/s/l/lib/del/compass/room, per-user state) must
    // never be served from Telegram's shared inline cache.
    // Default forwards to answerInlineQuery for test doubles.
    virtual bool answerInlineQueryEx(const std::string& inline_query_id,
                                     const Json& results,
                                     int cache_time_sec, bool is_personal,
                                     const std::string& switch_pm_text,
                                     const std::string& switch_pm_parameter,
                                     std::string* error_out = nullptr) {
        (void)is_personal;
        return answerInlineQuery(inline_query_id, results, cache_time_sec,
                                 switch_pm_text, switch_pm_parameter,
                                 error_out);
    }
    // editInlineMessageMedia: replace a sent inline result's media
    // with a local audio file (chosen-result upgrade, lemonic
    // chosen_inline_result.ts). Default: unsupported (test doubles
    // that do not exercise it).
    virtual bool editInlineMessageAudio(
        const std::string& inline_message_id, const std::string& file_path,
        const std::string& title, const std::string& performer,
        int64_t duration_sec, const std::string& caption,
        const InlineKeyboard& kb, std::string* error_out = nullptr) {
        (void)inline_message_id; (void)file_path; (void)title;
        (void)performer; (void)duration_sec; (void)caption; (void)kb;
        if (error_out) *error_out = "editInlineMessageMedia unsupported";
        return false;
    }

    // getFile/download: download a Telegram file by remote file id
    // into the TDLib files dir (synchronous downloadFile); saved_path_out
    // receives the local path. False + error on any failure.
    virtual bool downloadFile(const std::string& file_id,
                              const std::string& dest_dir,
                              std::string& saved_path_out,
                              std::string& error_out) = 0;
    // getChatMember(chat_id, user_id) -> status string ("creator",
    // "administrator", "member", "restricted", "left", "kicked") or "".
    virtual std::string getChatMemberStatus(int64_t chat_id,
                                            int64_t user_id) = 0;
    virtual MiniAppChatAccess miniAppAccess(int64_t, int64_t, bool) { return {}; }
    // getChatAdministrators -> ids of creator + administrators.
    virtual std::vector<int64_t> getChatAdministrators(int64_t chat_id) = 0;
    // getChat(id or @username) -> chat id, or 0.
    virtual int64_t getChatId(const std::string& username_or_id) = 0;

    // deleteMessage / leaveChat / forwardMessage / copyMessage — used by
    // clean mode, cmddelete, /broadcast and bot-removed handling.
    virtual bool deleteMessage(int64_t chat_id, int64_t message_id) = 0;
    virtual bool leaveChat(int64_t chat_id) = 0;
    virtual bool forwardMessage(int64_t to_chat, int64_t from_chat,
                                int64_t message_id) = 0;
    virtual bool copyMessage(int64_t to_chat, int64_t from_chat,
                             int64_t message_id) = 0;
    // Id-returning forward/copy for broadcast cleanup (port group
    // A item 6): the delivered message id, 0 when delivered but
    // the id is unknown (test doubles), -1 on failure.
    virtual int64_t forwardMessageId(int64_t to_chat, int64_t from_chat,
                                     int64_t message_id) {
        return forwardMessage(to_chat, from_chat, message_id) ? 0 : -1;
    }
    virtual int64_t copyMessageId(int64_t to_chat, int64_t from_chat,
                                  int64_t message_id) {
        return copyMessage(to_chat, from_chat, message_id) ? 0 : -1;
    }
    // sendDocument(chat_id, filename, content, caption): the /broadcast
    // failure list goes out as an errors.txt attachment.
    virtual int64_t sendDocument(int64_t chat_id,
                                 const std::string& filename,
                                 const std::string& content,
                                 const std::string& caption,
                                 std::string* error_out = nullptr) = 0;
    // Send an audio file from disk. Used for FX results (§8).
    virtual int64_t sendAudioFile(int64_t chat_id,
                                  const std::string& file_path,
                                  const std::string& caption,
                                  std::string* error_out = nullptr) = 0;
    // Send a file from disk as a document. Used for Spotify playlist
    // ZIPs and .lrc lyric files (§8, §6).
    virtual int64_t sendFile(int64_t chat_id, const std::string& file_path,
                             const std::string& caption,
                             std::string* error_out = nullptr) = 0;
    // Send audio by remote file_id with an optional caption and inline
    // keyboard. Used for the §22 share flow.
    virtual int64_t sendAudio(int64_t chat_id, const std::string& audio,
                              const std::string& caption,
                              const InlineKeyboard& kb,
                              std::string* error_out = nullptr) = 0;
    // Invite-link-era helper kept for the share flow: resolve a user id
    // to a display name (best effort).
    virtual std::string getUserMention(int64_t user_id) = 0;
    // Assistant auto-join (NoxBeats ensure_assistant / TgMusicBot
    // membership.go): bot creates invite link, unbans, approves join
    // request. Default: unsupported (test doubles).
    virtual std::string createChatInviteLink(int64_t chat_id,
                                             std::string* error_out = nullptr) {
        if (error_out) *error_out = "unsupported";
        return "";
    }
    virtual bool unbanChatMember(int64_t chat_id, int64_t user_id) { return false; }
    virtual bool approveChatJoinRequest(int64_t chat_id, int64_t user_id) { return false; }
    // getUserProfileAudios(user_id, limit): the user's profile
    // audios (item 9). Default: unsupported (test doubles opt in).
    virtual bool getUserProfileAudios(int64_t user_id, int limit,
                                      std::vector<ProfileAudio>& out,
                                      std::string& error_out) {
        (void)user_id; (void)limit; (void)out;
        error_out = "unsupported";
        return false;
    }
    // getMessage -> audio remote file id + size/duration (item 12
    // file-id capture after a send). Default: unsupported.
    // TODO1-D moderation (Parvati admin.rs): setChatMemberStatus
    // kinds ban|kick|unban|promote|demote; until_date unix (0 =
    // forever, ban only). Default: unsupported (test doubles opt in).
    virtual bool setMemberStatus(int64_t, int64_t, const std::string&,
                                 int64_t, std::string* error_out = nullptr) {
        if (error_out) *error_out = "unsupported";
        return false;
    }
    virtual bool pinMessage(int64_t, int64_t, bool,
                            std::string* error_out = nullptr) {
        if (error_out) *error_out = "unsupported";
        return false;
    }
    // Batch delete (purge): ids deleted best-effort in one call.
    virtual bool deleteMessages(int64_t, const std::vector<int64_t>&,
                                std::string* error_out = nullptr) {
        if (error_out) *error_out = "unsupported";
        return false;
    }
    // Send into a forum thread (daslui voting thread). Default:
    // plain send ignoring the thread (test doubles).
    virtual int64_t sendMessageHtmlThread(int64_t chat_id,
                                          const std::string& text,
                                          const InlineKeyboard& kb,
                                          int64_t /*thread_id*/,
                                          std::string* error_out = nullptr) {
        return sendMessageHtml(chat_id, text, kb, 0, error_out);
    }
    // TODO1-D MiniApp chat (Parvati webapp chat/members): raw TDLib
    // getChatHistory / getSupergroupMembers / addMessageReaction /
    // viewMessages, JSON out. Default: unsupported.
    virtual bool chatHistory(int64_t, int, Json&,
                             std::string* error_out = nullptr) {
        if (error_out) *error_out = "unsupported";
        return false;
    }
    virtual bool chatMembers(int64_t, int, Json&,
                             std::string* error_out = nullptr) {
        if (error_out) *error_out = "unsupported";
        return false;
    }
    virtual bool reactMessage(int64_t, int64_t, const std::string&,
                              std::string* error_out = nullptr) {
        if (error_out) *error_out = "unsupported";
        return false;
    }
    virtual bool viewMessages(int64_t, const std::vector<int64_t>&) {
        return false;
    }
    virtual bool getMessageAudioFileId(int64_t chat_id, int64_t message_id,
                                       std::string& file_id_out,
                                       int64_t& size_out,
                                       int64_t& duration_out) {
        (void)chat_id; (void)message_id;
        file_id_out.clear(); size_out = 0; duration_out = 0;
        return false;
    }
};

// TelegramSender over the TDLib bot session (TdLibClient::call).
// All calls run on the thread that invokes the sender — the dispatcher
// guarantees that is the main thread (see the file header note).
class TdLibTelegramSender : public TelegramSender {
public:
    // data_dir is used for the sendDocument temp file only.
    // sender_is_bot: the session kind. richMessageSourceHtml is
    // bots-only; a non-bot (assistant/userbot) sender is gated to
    // richMessageSourceBlocks + classic fallback in sendRichMessage
    // (DESIGN-UNIFY §4.7). Production constructs this over the bot
    // session; the assistant session never sends messages today.
    TdLibTelegramSender(TdLibClient& bot, std::string data_dir,
                        bool sender_is_bot = true);
    bool senderIsBot() const { return sender_is_bot_; }
    bool sendMessage(int64_t chat_id, const std::string& text,
                     std::string& error_out) override;
    int64_t sendMessageId(int64_t chat_id, const std::string& text,
                          int64_t reply_to = 0,
                          std::string* error_out = nullptr) override;
    int64_t sendPlainTextId(int64_t chat_id, const std::string& text,
                            int64_t reply_to = 0,
                            std::string* error_out = nullptr) override;
    int64_t sendMessageHtml(int64_t chat_id, const std::string& text,
                            const InlineKeyboard& kb, int64_t reply_to = 0,
                            std::string* error_out = nullptr) override;
    int64_t sendRichMessage(int64_t chat_id, const rich::RichMessage& msg,
                            const InlineKeyboard& kb, int64_t reply_to = 0,
                            std::string* error_out = nullptr,
                            const std::string& classic_fallback = "") override;
    int64_t sendMessageReplyKb(int64_t chat_id, const std::string& text,
                               const ReplyKeyboard& kb, int64_t reply_to = 0,
                               std::string* error_out = nullptr) override;
    int64_t sendMessageRemoveKb(int64_t chat_id, const std::string& text,
                                int64_t reply_to = 0,
                                std::string* error_out = nullptr) override;
    int64_t sendPhoto(int64_t chat_id, const std::string& photo,
                      const std::string& caption, const InlineKeyboard& kb,
                      std::string* error_out = nullptr) override;
    bool editMessageText(int64_t chat_id, int64_t message_id,
                         const std::string& text, const InlineKeyboard& kb,
                         std::string* error_out = nullptr) override;
    bool editRichMessage(int64_t chat_id, int64_t message_id,
                         const rich::RichMessage& msg,
                         const InlineKeyboard& kb,
                         std::string* error_out = nullptr) override;
    bool editMessageCaption(int64_t chat_id, int64_t message_id,
                            const std::string& caption,
                            const InlineKeyboard& kb,
                            std::string* error_out = nullptr) override;
    bool editMessageReplyMarkup(int64_t chat_id, int64_t message_id,
                                const InlineKeyboard& kb,
                                std::string* error_out = nullptr) override;
    bool answerCallbackQuery(const std::string& callback_query_id,
                             const std::string& text, bool show_alert,
                             int cache_time_sec = 0,
                             std::string* error_out = nullptr) override;
    bool answerInlineQuery(const std::string& inline_query_id,
                           const Json& results, int cache_time_sec,
                           const std::string& switch_pm_text,
                           const std::string& switch_pm_parameter,
                           std::string* error_out = nullptr) override;
    bool answerInlineQueryEx(const std::string& inline_query_id,
                             const Json& results, int cache_time_sec,
                             bool is_personal,
                             const std::string& switch_pm_text,
                             const std::string& switch_pm_parameter,
                             std::string* error_out = nullptr) override;
    bool editInlineMessageAudio(const std::string& inline_message_id,
                                const std::string& file_path,
                                const std::string& title,
                                const std::string& performer,
                                int64_t duration_sec,
                                const std::string& caption,
                                const InlineKeyboard& kb,
                                std::string* error_out = nullptr) override;
    bool downloadFile(const std::string& file_id,
                      const std::string& dest_dir,
                      std::string& saved_path_out,
                      std::string& error_out) override;
    std::string getChatMemberStatus(int64_t chat_id,
                                    int64_t user_id) override;
    MiniAppChatAccess miniAppAccess(int64_t chat_id, int64_t user_id,
                                  bool for_send) override;
    std::vector<int64_t> getChatAdministrators(int64_t chat_id) override;
    int64_t getChatId(const std::string& username_or_id) override;
    bool deleteMessage(int64_t chat_id, int64_t message_id) override;
    bool leaveChat(int64_t chat_id) override;
    bool forwardMessage(int64_t to_chat, int64_t from_chat,
                        int64_t message_id) override;
    bool copyMessage(int64_t to_chat, int64_t from_chat,
                     int64_t message_id) override;
    int64_t forwardMessageId(int64_t to_chat, int64_t from_chat,
                             int64_t message_id) override;
    int64_t copyMessageId(int64_t to_chat, int64_t from_chat,
                          int64_t message_id) override;
    int64_t sendDocument(int64_t chat_id, const std::string& filename,
                         const std::string& content,
                         const std::string& caption,
                         std::string* error_out = nullptr) override;
    int64_t sendAudioFile(int64_t chat_id, const std::string& file_path,
                          const std::string& caption,
                          std::string* error_out = nullptr) override;
    int64_t sendFile(int64_t chat_id, const std::string& file_path,
                     const std::string& caption,
                     std::string* error_out = nullptr) override;
    int64_t sendAudio(int64_t chat_id, const std::string& audio,
                      const std::string& caption, const InlineKeyboard& kb,
                      std::string* error_out = nullptr) override;
    std::string getUserMention(int64_t user_id) override;
    bool setMemberStatus(int64_t chat_id, int64_t user_id,
                         const std::string& kind, int64_t until_date,
                         std::string* error_out = nullptr) override;
    bool pinMessage(int64_t chat_id, int64_t message_id, bool unpin,
                    std::string* error_out = nullptr) override;
    bool deleteMessages(int64_t chat_id,
                        const std::vector<int64_t>& message_ids,
                        std::string* error_out = nullptr) override;
    int64_t sendMessageHtmlThread(int64_t chat_id, const std::string& text,
                                  const InlineKeyboard& kb,
                                  int64_t thread_id,
                                  std::string* error_out = nullptr) override;
    bool chatHistory(int64_t chat_id, int limit, Json& out,
                     std::string* error_out = nullptr) override;
    bool chatMembers(int64_t chat_id, int limit, Json& out,
                     std::string* error_out = nullptr) override;
    bool reactMessage(int64_t chat_id, int64_t message_id,
                      const std::string& emoji,
                      std::string* error_out = nullptr) override;
    bool viewMessages(int64_t chat_id,
                      const std::vector<int64_t>& message_ids) override;
    std::string createChatInviteLink(int64_t chat_id,
                                     std::string* error_out = nullptr) override;
    bool unbanChatMember(int64_t chat_id, int64_t user_id) override;
    bool approveChatJoinRequest(int64_t chat_id, int64_t user_id) override;
    bool getUserProfileAudios(int64_t user_id, int limit,
                              std::vector<ProfileAudio>& out,
                              std::string& error_out) override;
    bool getMessageAudioFileId(int64_t chat_id, int64_t message_id,
                               std::string& file_id_out, int64_t& size_out,
                               int64_t& duration_out) override;

    // TDLib replyMarkup JSON for an inline keyboard (Json(nullptr)
    // when empty = "pass null if none"). Public so the serialisation
    // is directly testable (tdlib_test): a copy button must serialise
    // as inlineKeyboardButtonTypeCopyText with no callback data.
    static Json inlineMarkup(const InlineKeyboard& kb);

private:
    // parseTextEntities (HTML) or a plain formattedText when
    // parse_mode is empty. Json() (null) + error_out on parse failure.
    // TdLibClient has the same helpers but they are private, so the
    // sender builds the formattedText itself via bot_.call().
    Json formattedText(const std::string& text, const std::string& parse_mode,
                       std::string& error_out);
    // inputMessageText content object for `text` (Json() on failure).
    Json inputMessageText(const std::string& text,
                          const std::string& parse_mode,
                          std::string& error_out);
    static Json replyMarkup(const ReplyKeyboard& kb);
    // One Bot API-shaped InlineQueryResult -> its TDLib
    // inputInlineQueryResult (audio keeps audio_url; article keeps its
    // message_text).
    static Json inlineResult(const Json& r, TdLibClient& bot);
    // sendMessage with a prebuilt content object + markup. Returns the
    // new message id, -1 + error_out on failure.
    int64_t sendWithContent(int64_t chat_id, const Json& content,
                            const Json& reply_markup, int64_t reply_to,
                            std::string* error_out);
    // Send a local file as audio (audio=true) or document (false).
    int64_t sendLocalFile(int64_t chat_id, const std::string& file_path,
                          const std::string& caption, bool audio,
                          std::string* error_out);

    // Rich send with a prebuilt reply_markup (inline/reply/remove
    // keyboard variants share the fallback logic).
    int64_t sendRichWithMarkup(int64_t chat_id,
                               const rich::RichMessage& msg,
                               const Json& reply_markup, int64_t reply_to,
                               const std::string& classic_fallback,
                               std::string* error_out);
    // Classic resend for a failed rich send: classic HTML via
    // parseTextEntities, plain stripped text if that parse fails.
    int64_t sendClassicFallback(int64_t chat_id,
                                const std::string& classic_html,
                                const Json& reply_markup, int64_t reply_to,
                                const std::string& rich_error,
                                std::string* error_out);
    // Rich-media equivalent for a caption classic cannot carry:
    // media block + caption text blocks. kind: photo|audio|document.
    int64_t sendRichMediaCaption(int64_t chat_id, const std::string& kind,
                                 const std::string& file,
                                 const std::string& caption_html,
                                 const InlineKeyboard& kb,
                                 std::string* error_out);

    TdLibClient& bot_;
    std::string data_dir_;
    bool sender_is_bot_ = true;
};

struct CommandContext {
    TgMessage message;
    std::string command;  // lowercased, without leading '/' or @bot suffix
    std::string args;     // raw argument text after the command
    bool via_channel = false;  // c-command: run against the linked channel
    // s-alias invocation (TgMusicBot SupportsSilence: /splay, /sskip,
    // /sstop, /spause, /sresume): the base handler runs exactly as
    // for the plain command, except its SUCCESS message is
    // suppressed. Usage replies, denials, progress and backend
    // errors stay visible — silence covers only the success outcome.
    bool silent_success = false;
    // Phase 1 telemetry: steady-clock microseconds when
    // Dispatcher::handleMessage received this command (0 = unknown,
    // e.g. a context built outside handleMessage). t_dispatch_to_ipc
    // measures from here to the engine IPC post.
    int64_t receipt_us = 0;
};

class Dispatcher {
public:
    Dispatcher(const Config& cfg, TelegramSender& tg, IpcClient& ipc,
               Store& store, TdLibClient& assistant, RateLimiter& limiter,
               const std::string& bot_username);
    ~Dispatcher();

    // Handle one incoming message. Non-commands and denied commands are
    // answered (or ignored) here, never by the caller.
    void handleMessage(const TgMessage& msg);
    std::string startPmText(const TgUser& user) const;
    std::string helpMenuText() const;
    std::string stoppedCardText(const TgCallbackQuery& cq) const;

    // Handle one callback_query update (Phase 9, UI_INVENTORY.md §1):
    // the "pl:<domain>:<verb>[:<arg>…]" namespace only. Unknown
    // callbacks (empty / over-64-byte / non-pl: data, unknown domain)
    // get a silent ack — empty text, query still answered — by direct
    // user order 2026-11-05, overriding the locked §7.5 "never
    // silent" rule for this point only (see phase10/PHASE10.md). A
    // known domain keeps its own honest alerts for a malformed verb
    // or bad arguments. Wrong-user taps get the "You aren't allowed"
    // toast (admin-or-requester gate per row), except the remix /menu
    // panel rule where other users are silently ignored.
    void handleCallback(const TgCallbackQuery& cq);
    // Handle one my_chat_member update (bot status change): the
    // demotion goodbye (§2) — the bot sends the notice and leaves when
    // it loses admin rights in a group.
    void handleMyChatMember(const TgChatMemberUpdate& upd);
    // Handle one chat_member update for a non-bot member whose
    // transition touches administrator/creator status (remix
    // chat_member_updated): re-fetch the chat admin list so the admin
    // cache (10 min TTL) does not serve a stale list after a
    // promotion/demotion. Returns true when the cache was refreshed;
    // ordinary member joins/leaves return false and refresh nothing.
    bool handleAdminTransition(const TgChatMemberUpdate& upd);
    // Handle one inline_query update (Phase 9 gaps, §13): the core
    // calls search.inline (vc-ts /v1/inline) and renders the
    // InlineQueryResult objects itself — vc-ts returns Tracks only.
    // Modes mirror vc-ts resolvers.js inlineMode. np/s/l pass the
    // chat_id from last_chat:<user> (ruling 2); l fetches the lyrics
    // text via /v1/lyrics with the same chat_id (ruling 3). lib/del
    // return empty results (no library backend — ruling 1).
    // Blacklisted users and (under maintenance) non-sudo users get
    // empty results, silently — the same rule as chat auth (§13).
    void handleInlineQuery(const TgInlineQuery& iq);
    // Chosen inline result (lemonic chosen_inline_result.ts): when
    // the sent result was an article (no stream URL), download the
    // track and edit the inline message into real audio in place.
    void handleChosenInlineResult(const TgChosenInlineResult& chosen);
    // Forward a DM media message to the pending share target (§22).
    // Audio/voice go by file_id with the feedback buttons; other
    // media is forwarded as-is (no send-by-file_id call exists for
    // it). Returns true when a pending target consumed the message.
    bool forwardShareMedia(const TgMessage& msg);

    // --- Backend-driven duplex hooks (Phase 2) ---------------------------
    // Backend event (TrackStarted / TrackAdvanced / TrackEnded /
    // QueueEmpty / DownloadReady / VoiceError). Called on the IpcClient
    // reader thread: it only enqueues the event (fast, non-blocking).
    // Main drains it with processPendingWork().
    void onBackendEvent(const std::string& event, const Json& data);
    // Backend JoinRequest (duplex handshake, contracts/uds-protocol.md
    // §6): {chat_id, local_sdp}. Called on an IpcClient worker thread:
    // it enqueues the request and blocks on the future — main drains it
    // with processPendingWork(), runs the TDLib joinVideoChat on the
    // shared assistant session, and the returned Json becomes the
    // JoinResponse data {remote_sdp, group_call_id} (or an error object
    // when the join fails).
    Json onJoinRequest(const Json& request);
    // Drain everything queued by onBackendEvent / onJoinRequest / the
    // background sweeper. MAIN THREAD ONLY (it calls TDLib). Main calls
    // this once per loop iteration; tests call it directly after
    // enqueueing.
    void processPendingWork();
    // 15s now-playing progress refresh (seek bar must move while
    // playing; before, it only changed on button taps).
    void tickProgressCards();
    std::chrono::steady_clock::time_point last_progress_tick_{};
    // Assistant-session TDLib update (main thread). Only
    // updateGroupCallParticipant is acted on: it feeds the
    // backend's live-voice speaker detection
    // (livevoice.participant) with the participant's SSRC,
    // speaking flag and join/leave transition. Everything else
    // is dropped — the assistant is not a command surface.
    void onAssistantUpdate(const Json& upd);

    // Background loop: clean-mode sweeper only (the 5-second
    // loop/autoplay watcher and the core-follow pass are deleted —
    // track transitions are backend-driven events now).
    void startBackground();
    void stopBackground();
    void setBotId(int64_t id) { bot_id_ = id; }
    // Step 5: the assistant account id (membership/activity intake
    // watches the assistant session, Parlay's own account). Setting
    // it also clears stored transport state (activity.reset:
    // connected state never survives a restart).
    void setAssistantId(int64_t id);
    int64_t assistantId() const { return assistant_id_; }
    // Assistant pool (TODO1-B): main wires the dual session so
    // join/leave/ensure can route to assistant-2..N; account ids
    // per pool index for membership checks.
    void setAssistantPool(TdLibDualSession* pool) { pool_ = pool; }
    void setAssistantAccountId(int index, int64_t id) {
        assistant_account_ids_[index] = id;
        if (index == 0) assistant_id_ = id;
    }
    int64_t assistantAccountId(int index) const {
        auto it = assistant_account_ids_.find(index);
        return it == assistant_account_ids_.end() ? 0 : it->second;
    }
    // Step 5 membership audit: one updateChatMember for the bot or
    // assistant account. Added/removed transitions are appended to
    // the backend audit bucket (membership.event) and, for the
    // assistant, notified to the owner as a rich card (never into
    // the triggering chat — Parlay MembershipNotifier). A removal
    // also marks VC activity membership_removed. Returns true when
    // an audit row was written.
    bool handleMembershipUpdate(const TgChatMemberUpdate& upd,
                                int64_t account_id);
    // Step 5 VC activity: assistant-session group-call observations
    // (updateGroupCall / updateChatVideoChat / participant row),
    // merged into the backend vc_activity bucket via activity.*.
    void handleGroupCallUpdate(const TgGroupCallUpdate& upd);
    void handleGroupCallParticipant(
        const TgGroupCallParticipantUpdate& upd);
    void setBotUsername(const std::string& name) { bot_username_ = name; }

    // HTTP API seam (core_api.hpp VcStateProvider): live engine state
    // for one chat, for GET /api/now-playing and GET /api/queue.
    // apiNowPlaying returns the whole now-playing object; false when
    // the backend reports no state (or none is reachable).
    bool apiNowPlaying(int64_t chat_id, Json& np_out, std::string& error);
    // The backend's queue list (POST /v1/queue action=list).
    bool apiQueueList(int64_t chat_id, Json& queue_out, std::string& error);
    // vc.join (POST /v1/join): join the chat's voice call through the
    // unified backend. True only after a real join (or when the chat is
    // already in a call); false + error when the backend cannot join.
    // Called by the HTTP API; the Telegram /join command is onJoin.
    bool joinVoice(int64_t chat_id, std::string& error);
    // vc.mute (POST /v1/mute): mute (mute=true) or unmute the chat's
    // voice call through the unified backend. Same mute as /mute,
    // minus the Telegram permission check and reply. False + error
    // when nothing is playing or the backend mute/unmute fails.
    bool muteVoice(int64_t chat_id, bool mute, std::string& error);
    // TODO1-D MiniApp chat (Parvati webapp chat/members/admin/DM):
    // one entry for core_api /v1/chat/* — op history|send|delete|
    // react|read|members|ban|unban|dm, args flat JSON, result JSON.
    // Caller (backend gateway) has already authenticated the MiniApp
    // user; user_id here is that user, checked for chat admin on
    // ban/unban and for membership-known chats on send/history.
    bool apiChat(const std::string& op, const Json& args, Json& out,
                 std::string& error);

    // Pure /speedtest helpers (no I/O; unit-tested in
    // dispatcher_test.cpp): Mbps from a byte count + elapsed seconds,
    // and the reply text from a download result + an upload outcome.
    static double speedMbps(size_t bytes, double secs);
    static std::string formatSpeedtest(double down_mbps, bool up_ok,
                                       double up_mbps, int up_status,
                                       const std::string& up_error);

private:
    enum class Scope { Any, Group, Private };
    enum class Perm { Everyone, Sudo, Owner };
    using Handler = std::function<void(const CommandContext&)>;
    struct Route {
        std::vector<std::string> cmds;
        Scope scope;
        Perm perm;
        Handler fn;
    };
    void registerCommands();

    // --- permission model (NoxBeats cmd/common.cpp) ---
    bool chatAllowed(int64_t chat_id) const;
    bool isOwner(int64_t user_id) const {
        return cfg_.owner_id != 0 && user_id == cfg_.owner_id;
    }
    bool isSudo(int64_t user_id) const;
    bool isBlUser(int64_t user_id) const;
    bool isBlChat(int64_t chat_id) const;
    // Group admin check: cached admin list (10 min TTL) then live
    // getChatMember (creator/administrator).
    bool isChatAdmin(int64_t chat_id, int64_t user_id);
    std::vector<int64_t> cachedAdmins(int64_t chat_id, bool reload = false);
    // admin_check: private chat -> true; sudo/admin -> true; else reply.
    bool adminCheck(const CommandContext& ctx);
    // can_manage_vc: admin_mode 0 = admins+auth, 1 = admins only,
    // 2 = everyone; sudo always passes.
    bool canManageVc(const CommandContext& ctx);
    // /play gate: play_mode admin-only (or force) needs admin/auth/sudo.
    bool playAllowed(const CommandContext& ctx, bool force);
    // Token-bucket gate (RateLimiter, per-chat + per-user). True when
    // the command may run; false when the limiter denied it — the
    // denial is answered HERE with the limiter's honest reason string
    // (no silent drops, ever), so the caller just stops.
    bool checkRateLimit(const CommandContext& ctx);
    bool maintenanceOn() const;

    // --- chat settings (Q7 rewire, Phase 6) -------------------------
    // The backend's bbolt store is the SINGLE home for the 15
    // chat.settings keys (FINAL-ARCHITECTURE.md §1.3 Part 2); the
    // core never keeps a second copy in state.json. settingsFor()
    // fetches them over UDS (chat.settings get-all) and caches the
    // snapshot in memory (60 s TTL, write-through on set); when the
    // backend is down it serves the cached snapshot if one exists,
    // else the locked defaults, and settingsLive() reports false so
    // status replies can say so honestly. setSetting() posts one key
    // and updates the cache on success. chatSettings() /
    // saveChatSettings() are the panel snapshot + diffed write-back
    // (only changed keys are posted); saveChatSettings() returns
    // false when a write failed so the caller never claims success.
    ui_texts::ChatSettings settingsFor(int64_t chat_id);
    bool settingsLive(int64_t chat_id);
    bool setSetting(int64_t chat_id, const std::string& key,
                    const Json& value);
    // Per-chat RUNTIME fields (NOT settings): core-voice session
    // state (loop/speed/bass/muted), channel-play link (cplay),
    // RTMP ingest (rtmp_url/rtmp_key), last played track
    // (last_track). They live in state.json under the "chatrt:"
    // hash — never in the settings hash — because no backend home
    // exists for them (they describe the core's own voice session
    // and routing, not the backend room). Reads fall back to the
    // legacy "chat:" hash once, so a pre-rewire cplay/rtmp link
    // survives the upgrade; writes go to "chatrt:" only.
    std::string chatRtField(int64_t chat_id, const std::string& field,
                            const std::string& def = "") const;
    void setChatRtField(int64_t chat_id, const std::string& field,
                        const std::string& value);
    int chatRtIntField(int64_t chat_id, const std::string& field,
                       int def = 0) const;
    // Stored playback speed (0.5-2.0) for the chat, 1.0 when unset or
    // unparseable. Used by /speed reporting; the backend owns live
    // playback, so the value is stored for the backend's FX path.
    double chatRtSpeedField(int64_t chat_id) const;
    bool isAuthUser(int64_t chat_id, int64_t user_id) const;
    // Effective voice-chat target: linked channel when via_channel.
    int64_t vcTarget(const CommandContext& ctx) const;
    bool isPrivate(const CommandContext& ctx) const {
        return ctx.message.chat.type == "private";
    }
    bool isGroup(const CommandContext& ctx) const {
        return ctx.message.chat.type == "group" ||
               ctx.message.chat.type == "supergroup";
    }

    // --- duplex join (assistant session, shared — never a second
    // client on data/tdlib) -------------------------------------------------
    // getChat -> video_chat.group_call_id (0 = none, -1 + error on
    // failure); createVideoChat when none exists; joinVideoChat(local
    // SDP) -> remote transport payload. Ported from the deleted
    // TdLibVoiceCall (voice_call.cpp) minus the ntgcalls half: the
    // backend owns the call and the audio, the core only signals.
    int32_t groupCallId(int64_t chat_id, std::string& error);
    int32_t groupCallId(TdLibClient& client, int64_t chat_id,
                        std::string& error);
    int32_t createVideoChat(int64_t chat_id, const std::string& title,
                            std::string& error);
    int32_t createVideoChat(TdLibClient& client, int64_t chat_id,
                            const std::string& title, std::string& error);
    std::string joinVideoChat(int32_t group_call_id,
                              const std::string& local_sdp, bool video,
                              std::string& error);
    std::string joinVideoChat(TdLibClient& client,
                              int32_t group_call_id,
                              const std::string& local_sdp, bool video,
                              std::string& error);
    // Pool routing helpers.
    TdLibClient* assistantClientFor(const std::string& assistant_id);
    int assistantIndexFor(const std::string& assistant_id) const;
    // Full join for one JoinRequest: resolve/create the video chat,
    // joinVideoChat, fill response_out {remote_sdp, group_call_id}.
    // False + error when any step fails (no fake success).
    bool doJoinVideoChat(int64_t chat_id, const std::string& local_sdp,
                         Json& response_out, std::string& error,
                         bool video = false);
    bool doJoinVideoChat(int64_t chat_id, const std::string& local_sdp,
                         const std::string& assistant_id,
                         Json& response_out, std::string& error,
                         bool video = false);
    // Main-thread handling of one dequeued backend event.
    void onTrackEvent(const std::string& event, const Json& data);
    // PlayProgress event for an in-flight /play: deliberately no UI
    // (user order 2026-12-12: no next-action narration; the emoji
    // ack is edited once, into the final card).
    void onPlayProgress(const Json& data);
    // --- /play async status flow (NoxBeats/TgMusicBot/Parvati) --------
    // Send the status message the moment /play lands and register it
    // as the chat's in-flight play (-1 on failure; the caller then
    // falls back to the legacy synchronous path). The message is a
    // reply to the command but is deliberately NOT clean-delete
    // scheduled: it morphs into the final card, and scheduling a
    // delete would delete that card.
    int64_t sendPlayStatus(const CommandContext& ctx, int64_t chat,
                           const std::string& text);
    // Drop the in-flight status for a chat (delete the message best
    // effort, clear the registration). Used when the final card is
    // sent as a fresh message, or when an edit fallback replies
    // separately — never leave a stale "Searching…" behind.
    void dropPlayStatus(int64_t chat, int64_t status_id);
    // Forget the registration without deleting the message (the
    // message already became the final card, or was deleted).
    void clearPlayStatus(int64_t chat, int64_t status_id);
    // Edit a registered status message. Edits are throttled to one
    // per second per chat (Telegram flood control on same-message
    // edits); a throttled edit is remembered as pending and applied
    // by flushPlayStatusEdits(). `force` bypasses the throttle for
    // terminal states (final card / error). Identical text is never
    // re-sent (TDLib 400 "message is not modified"). False when the
    // status is gone or the edit failed — the caller falls back to a
    // fresh reply so the outcome is still shown.
    bool editPlayStatus(int64_t chat, int64_t status_id,
                        const std::string& text, const InlineKeyboard& kb,
                        bool force);
    // Apply pending throttled status edits whose window has elapsed.
    // Called from processPendingWork() (the pump drains ~1/s, so a
    // slow stage still surfaces within about a second).
    void flushPlayStatusEdits();
    bool editPlayStatusError(int64_t chat, int64_t status_id,
                             const IpcResult& r);
    // Run one vc.play off the main thread: the blocking IPC happens
    // on a worker thread (IpcClient::call is multiplexed and safe
    // from any thread) while the main thread keeps pumping, so
    // backend PlayProgress events can edit the status message live.
    // The outcome is enqueued to pending_work_ and rendered on the
    // main thread by finishPlay(..., status_msg_id).
    void startPlayWorker(CommandContext ctx, Json body, int64_t chat,
                         int64_t status_id, std::string query,
                         bool was_active, std::string old_id);
    // Render the now-playing text card (text + keyboard) for a
    // now_playing object, exactly as sendNowPlayingCard's text path
    // does — shared so the status message can be edited into the
    // final card instead of sending a second message. False when
    // there is no track (the caller falls back to sendNowPlayingCard).
    // Also returns the normalized state line (the "Now playing"
    // duplicate heading stripped) and the card track, which the rich
    // photo path needs.
    bool nowPlayingCardParts(int64_t chat_id, const Json& np,
                             const std::string& state_line,
                             std::string& text_out,
                             InlineKeyboard& kb_out,
                             ui_texts::CardTrack& ct_out,
                             std::string& state_line_out);
    // Re-render the recorded now-playing card for a chat in place
    // (event path): edit the recorded card when one exists, else send
    // a fresh card. No-op when the backend reports no track.
    void editNowPlayingCard(int64_t chat_id, const Json& np);
    // Render the now-playing card text + keyboard for a chat and edit
    // the given card message with it (shared by refreshCard and the
    // event path).
    void refreshCardText(int64_t chat_id, int64_t message_id, bool is_photo,
                         const Json& np);

    // --- replies / IPC helpers ---
    // Replies and returns the new message id (-1 on failure); schedules
    // clean-mode deletion of the bot's message.
    int64_t reply(const CommandContext& ctx, const std::string& text);
    // HTML reply (Rich Message, like sendMessageHtml) + clean-mode
    // scheduling. All Phase 9 UI text goes through this; user-derived
    // text inside must already be HTML-escaped (ui_texts::htmlEscape).
    // On failure the TDLib error is reported to the owner (see
    // reportOwnerError) instead of being dropped silently.
    int64_t replyHtml(const CommandContext& ctx, const std::string& text);
    // HTML reply with an inline keyboard.
    int64_t replyKb(const CommandContext& ctx, const std::string& text,
                    const InlineKeyboard& kb);
    // Rich-card reply (rich_ui::RichCard: blocks + classic fallback
    // + styled keyboard). Falls back to replyKb(classic_html) when
    // the card failed to build; the sender itself falls back
    // rich->classic on send failure.
    int64_t replyRich(const CommandContext& ctx,
                      const rich_ui::RichCard& card);
    // HTML reply with a persistent reply keyboard (or remove the
    // keyboard when remove_kb is true).
    int64_t replyReplyKb(const CommandContext& ctx, const std::string& text,
                         const ReplyKeyboard& kb, bool remove_kb = false);
    // Photo reply (thumbnail rule §0.3): the card as the caption, HTML,
    // optional inline keyboard. Returns the message id, -1 on failure.
    // report=false suppresses the owner error DM: the thumbnail
    // callers fall back to a text card, so a photo failure there is
    // not an owner-visible problem.
    int64_t replyPhoto(const CommandContext& ctx, const std::string& photo,
                       const std::string& caption, const InlineKeyboard& kb,
                       bool report = true);
    // Answer a callback query: toast (alert=false) or alert dialog.
    bool answerCb(const TgCallbackQuery& cq, const std::string& text,
                  bool alert = false);
    // Edit the message a button sits on, in place. The card kind
    // (photo vs text) is read from the recorded card info so a photo
    // card is edited via editMessageCaption, a text card via
    // editMessageText. False when the edit fails (message gone, or
    // unchanged — "message is not modified" is a caller-level no-op).
    bool editCbCard(const TgCallbackQuery& cq, const std::string& text,
                    const InlineKeyboard& kb);
    // Photo/text-agnostic card edit (queue-port Tier 3, item 20 —
    // Parvati card_edit / NoxBeats edit_common): try the edit
    // matching the card kind first, fall back to the other kind on
    // failure, and always re-send the keyboard (omitting
    // reply_markup strips the buttons). The now-playing card edits
    // all go through here.
    bool editCard(int64_t chat_id, int64_t message_id, bool is_photo,
                  const std::string& text, const InlineKeyboard& kb,
                  std::string* err_out = nullptr);
    // Edit only the keyboard of the message a button sits on.
    bool editCbKeyboard(const TgCallbackQuery& cq, const InlineKeyboard& kb);
    void replyError(const CommandContext& ctx, const IpcResult& r);
    // Edit an existing message (the /play emoji ack) into the clean
    // error card. False when the edit failed (message gone).
    void logToLogger(const std::string& text);
    // Report an engine/send failure to the owner: one Rich Message
    // DM to cfg_.owner_id (works from any chat, including groups)
    // with the action, chat id and the TDLib error, plus the same
    // line on stderr. A failure to notify the owner is logged only
    // and never triggers another notification (no spam loops).
    // No-op when no owner is configured (owner_id == 0).
    void reportOwnerError(const std::string& action, int64_t chat_id,
                          const std::string& error);
    void scheduleDelete(int64_t chat_id, int64_t message_id, int minutes);
    void scheduleDeleteAfter(int64_t chat_id, int64_t message_id,
                             int seconds);
    void deleteCommandMessage(const CommandContext& ctx);

    // --- Phase 9 card rendering (ui_texts.hpp templates) -----------------
    // One Track -> CardTrack (title truncated to 25 chars, escaped,
    // duration humanized, requester label, queue token).
    static ui_texts::CardTrack cardTrack(const Json& track,
                                         const std::string& requester);
    // The Music163bot audio caption (§8), shared by /download and the
    // /start spotify---- deep link.
    static std::string audioCaption(const Json* track,
                                    const std::string& file_path,
                                    const std::string& title,
                                    const std::string& artist,
                                    const std::string& bot_username);
    std::string qualityLine(int64_t chat_id);
    ui_texts::CardTrack cardTrack(const Json& track, int64_t requested_by);
    // Per-chat settings snapshot (backend chat.settings, Q7) +
    // diffed write-back. False when a backend write failed.
    ui_texts::ChatSettings chatSettings(int64_t chat_id);
    bool saveChatSettings(int64_t chat_id, const ui_texts::ChatSettings& s);
    // Opus quality (quality.get surface, 2026-11-05): fetchQuality()
    // reads the effective config + per-field sources + DSP state +
    // library readback over UDS; false when the backend is down or
    // the response is unusable. renderQualityScreen() edits the
    // tapped message to the quality sub-screen (or the load-failure
    // screen with a Back button); it answers nothing — the caller
    // answers the callback query exactly once first.
    bool fetchQuality(int64_t chat_id, ui_texts::QualityInfo& out);
    void renderQualityScreen(const TgCallbackQuery& cq,
                             int from_page = 2);
    // Apply a quality change to the running call immediately
    // (backend rejoins + resumes same position). No-op when no
    // call is live. Returns false only on a live-apply failure.
    bool applyQualityLive(int64_t chat_id);
    bool thumbnailsOn(int64_t chat_id) {
        return settingsFor(chat_id).thumbnails;
    }
    // Effective card photo for a chat (NoxBeats DEFAULT_THUMB gated
    // by THUMB_GEN, §0.3): the track thumbnail, else the configured
    // default thumbnail, else "" (text card). The thumbnails setting
    // gates the whole chain: thumbnails off always yields "".
    std::string effectiveThumb(int64_t chat_id,
                               const std::string& track_thumb) {
        if (!thumbnailsOn(chat_id)) return "";
        if (!track_thumb.empty()) return track_thumb;
        return cfg_.default_thumbnail;
    }
    // Thumbnail source for a track JSON: the backend's cached local
    // path (thumbnail_path) when present, else the thumbnail URL. A
    // URL is not a valid inputFile, so the local path is what makes
    // the photo actually show; a URL falls through to the text card.
    static std::string trackThumb(const Json* track) {
        if (!track) return "";
        if (const Json* p = track->find("thumbnail_path"))
            if (!p->asString().empty()) return p->asString();
        if (const Json* t = track->find("thumbnail")) return t->asString();
        return "";
    }
    // Display name for a user: "FirstName (@username)" / "FirstName" /
    // the bare id when nothing else is known.
    static std::string displayName(const TgUser& u);
    std::string userLabel(const CommandContext& ctx) const {
        return displayName(ctx.message.from);
    }
    // Send the now-playing card for a chat: photo with caption when the
    // track has a thumbnail and thumbnails are on for the chat, text
    // fallback otherwise (§0.3). state_line is prepended when non-empty.
    // The sent message id + kind are recorded for /player re-send and
    // for callback edits. Returns the message id, -1 on failure.
    int64_t sendNowPlayingCard(int64_t chat_id, const Json& np,
                               const std::string& state_line = "");
    // Record / read the last now-playing card message for a chat:
    // store "card:<chat>" = "photo|<id>" or "text|<id>".
    void recordCard(int64_t chat_id, int64_t message_id, bool is_photo);
    // Queue-card lifecycle (2026-12-12): every queued card is
    // recorded by track token so it can be edited when the track
    // plays / is skipped / removed / the queue clears — never a
    // stale card with a dead Play Now button.
    void recordQueueCard(int64_t chat_id, const std::string& token,
                         int64_t message_id, const std::string& title);
    void settleQueueCard(int64_t chat_id, const std::string& token,
                         const std::string& state);
    void settleAllQueueCards(int64_t chat_id, const std::string& state);
    bool cardInfo(int64_t chat_id, int64_t& message_id, bool& is_photo);
    // Report a card's message id back to the backend (vc.card):
    // the backend persists it on the room's front track, so the id
    // survives a core restart. Fire-and-forget — a failed report
    // is a stderr line, never a card failure.
    void reportCardId(int64_t chat_id, const std::string& track_id,
                      int64_t message_id);
    // Render the rich /queue card (Yukki §3.4, §5): now-playing + up to
    // 15 up-next tracks with per-track delete buttons, Show-more after
    // 15. show_all=true renders the whole tail (after pl:queue:more).
    void renderQueueCard(const CommandContext& ctx, bool show_all);
    // Build the /queue card content without sending it, so the
    // callback path can edit the card in place. False when there is
    // no active playback (or the queue fetch fails).
    bool buildQueueCard(int64_t chat_id, bool show_all,
                        std::string& text_out, InlineKeyboard& kb_out,
                        std::string& thumb_out,
                        ui_texts::CardTrack* now_out = nullptr,
                        std::vector<ui_texts::CardTrack>* up_out = nullptr,
                        std::size_t* total_out = nullptr);
    // Resolve a queue token to its queue item (vc.queue list) + the
    // 1-based position the engine's remove action wants. False when
    // the token is unknown/expired.
    bool resolveQueueToken(int64_t chat_id, const std::string& token,
                           Json& item_out, int64_t& position_out);
    // Search sessions (pl:search pick/page, §7): the core stores the
    // last search per user ("search:<user>" = query \n results JSON)
    // plus the results message id ("searchmsg:<user>"), so a tap or a
    // reply with a number can resolve the pick without a new search.
    void storeSearchSession(int64_t user_id, const std::string& query,
                            const Json& results, int64_t message_id);
    bool loadSearchSession(int64_t user_id, std::string& query_out,
                           Json& results_out);
    // Inline-query support (§13, Phase 9 gaps): the chat the user was
    // last active in ("last_chat:<user>") — an inline_query carries no
    // chat id, so np/s/l use the user's most recent group chat.
    // Recorded on group text/commands and on callback presses; only
    // written when the value changes (no disk write per message).
    void noteLastChat(int64_t user_id, int64_t chat_id);
    // The chat to pass to search.inline for np/s/l: the stored last
    // chat, or 0 when unknown (the engine then returns empty).
    int64_t inlineChatId(int64_t user_id) const;
    // Inline mode of a raw query (mirrors vc-ts resolvers.js
    // inlineMode): np|s|l|lib|del|help|search|hint. arg is the text
    // after "lib "/"del "/"search ", or the whole query for search.
    static std::string inlineModeOf(const std::string& query,
                                    std::string& arg_out);
    // One Track -> one InlineQueryResult object. Audio when the track
    // carries a direct stream_url, otherwise an article (a page URL
    // is not playable audio: YouTube/lemonic search results carry
    // url only, JioSaavn carries stream_url). with_button adds the
    // [Open in Parlay Bot] deep-link button (search results only).
    Json inlineTrackResult(const Json& track, const std::string& id,
                           bool with_button);
    // One static article result (help / keyword / no-results /
    // type-help). description/thumb_url empty = omitted.
    static Json inlineArticleResult(const std::string& id,
                                    const std::string& title,
                                    const std::string& description,
                                    const std::string& message_text,
                                    const std::string& thumb_url);
    // Remember the last inline search results per user
    // ("inlinesearch:<user>" = results JSON) so the /start
    // spotify----{id} deep link can resolve the track to a URL.
    void storeInlineResults(int64_t user_id, const Json& results);
    bool loadInlineTrack(int64_t user_id, const std::string& track_id,
                         Json& track_out);
    // /start spotify----{id} (§13 lemonic): download the track the
    // inline result named and send the audio file in this chat.
    void deepLinkDownload(const CommandContext& ctx,
                          const std::string& track_id);
    // Deliver one Spotify playlist/album pick (cbDl zip / 1by1, §8):
    // mode "zip" sends one ZIP, mode "files" sends each track.
    void deliverSpotifyCollection(const TgCallbackQuery& cq,
                                  const std::string& url,
                                  const std::string& mode);
    // Search page rendering (§7, shared by /search and the
    // pl:search:page callback): header + 10 result lines + footer,
    // and the number-button keyboard (5/row) + prev/next page row.
    static std::string searchResultsText(const std::string& query,
                                         const Json& results, int page);
    static InlineKeyboard searchResultsKeyboard(int64_t user_id,
                                                const std::string& query,
                                                const Json& results,
                                                int page);
    static std::vector<rich_ui::SearchRow> searchResultRows(
        const Json& results, int page);
    // Play the search result at 1-based index n from the stored session.
    // False + error when there is no session or the index is out of range.
    bool playSearchPick(const TgCallbackQuery& cq, int64_t user_id, int n,
                        std::string& error);
    // The command list for the unknown-command / unhandled-text replies
    // (§3, rustify rule), filtered by the caller's access level.
    std::string availableCommandsList(bool is_sudo, bool is_owner) const;
    // Split a callback_data string on ':' ("pl:player:pause:-1001" ->
    // ["pl","player","pause","-1001"]).
    static std::vector<std::string> splitCb(const std::string& data);
    // Player/queue button gate (§28.2): sudo, chat admin, auth user, or
    // admin_mode==2 (everyone). False -> the caller answers the
    // "You aren't allowed" toast.
    bool callbackCanControl(int64_t chat_id, int64_t user_id);
    // Callback sub-handlers (one per §1 domain).
    void cbHelp(const TgCallbackQuery& cq,
                const std::vector<std::string>& parts);
    void cbStart(const TgCallbackQuery& cq);
    void cbClose(const TgCallbackQuery& cq);
    void cbPlayer(const TgCallbackQuery& cq,
                  const std::vector<std::string>& parts);
    // Play Now force button (queue-port Tier 3, item 23):
    // pl:play:force:<chat>:<token>.
    void cbPlay(const TgCallbackQuery& cq,
                const std::vector<std::string>& parts);
    void cbQueue(const TgCallbackQuery& cq,
                 const std::vector<std::string>& parts);
    void cbSet(const TgCallbackQuery& cq,
               const std::vector<std::string>& parts);
    void cbLang(const TgCallbackQuery& cq,
                const std::vector<std::string>& parts);
    void cbDl(const TgCallbackQuery& cq,
              const std::vector<std::string>& parts);
    void cbBcast(const TgCallbackQuery& cq);
    void cbAuth(const TgCallbackQuery& cq,
                const std::vector<std::string>& parts);
    void cbSearch(const TgCallbackQuery& cq,
                  const std::vector<std::string>& parts);
    void cbVote(const TgCallbackQuery& cq,
                const std::vector<std::string>& parts);
    void cbShare(const TgCallbackQuery& cq,
                 const std::vector<std::string>& parts);
    void cbDel(const TgCallbackQuery& cq,
               const std::vector<std::string>& parts);
    void cbLossy(const TgCallbackQuery& cq,
                 const std::vector<std::string>& parts);
    void cbRestart(const TgCallbackQuery& cq,
                   const std::vector<std::string>& parts);
    void cbDlset(const TgCallbackQuery& cq,
                 const std::vector<std::string>& parts);
    void cbSpotify(const TgCallbackQuery& cq,
                  const std::vector<std::string>& parts);
    // Step 5: pl:compass:fb:<token> — owner-bound +/- feedback.
    void cbCompass(const TgCallbackQuery& cq,
                   const std::vector<std::string>& parts);
    // Step 5 helpers: render a Compass item list as a rich card
    // (suggestions reply + hourly DM share this), and the backend
    // event that delivers hourly picks to the user's DM.
    rich_ui::RichCard compassCardFromItems(const std::string& title,
                                          const Json& items);
    void onCompassDelivery(const Json& data);
    // Inline "compass" query: suggestion articles with +/- buttons.
    void handleInlineCompass(const TgInlineQuery& iq);
    // Live-voice buttons (step 3): pl:live:<verb>:<chat>[:<arg>].
    void cbLive(const TgCallbackQuery& cq,
                const std::vector<std::string>& parts);
    // ML buttons (step 6): pl:ml:<verb>:<token>.
    void cbMl(const TgCallbackQuery& cq,
              const std::vector<std::string>& parts);
    bool mlTargetTrack(const CommandContext& ctx, std::string& track_id);
    // Run one player action for a chat (shared by /commands and
    // callbacks): pause/resume/replay/skip/stop/mute/unmute/seek±15/
    // autoplay/shuffle/refresh/voldec/volinc. Returns false + error
    // when nothing is playing or the backend refuses; the caller
    // answers the toast. On success the card is re-rendered in place
    // when edit_msg is set (callback path).
    bool playerAction(int64_t chat_id, const std::string& verb,
                      int64_t user_id, const TgCallbackQuery* cq,
                      std::string& error);
    // Play Now force (queue-port Tier 3, item 23 — shared by cbPlay
    // and the legacy pl:player:playnow button): resolve the queue
    // token to the track id and move the track to the front of the
    // waiting list via vc.play_next. Answers the outcome toast and,
    // on a move, re-renders the queued card at position #1. False
    // when the token is expired or the backend refuses (the toast is
    // already answered in that case).
    bool forcePlayNext(const TgCallbackQuery& cq, int64_t chat_id,
                       const std::string& token);
    // Shared vc.volume step (the /menu Vol-/Vol+ panel buttons and
    // the /volume text command): clamps the target to 0-200, posts
    // vc.volume, records the applied value in the runtime hash, and
    // returns the success toast in toast_out. False + the backend's
    // error message in toast_out when the backend refuses.
    bool applyVolume(const CommandContext& ctx, int64_t chat_id,
                     int target, std::string& toast_out);
    // Re-render the now-playing card in place on the callback's
    // message (after a player action). No-op when there is no card.
    void refreshCard(const TgCallbackQuery& cq, int64_t chat_id);
    // Re-render the /menu control panel in place on the callback's
    // message (remix §2.3): now/next lines + the panel
    // keyboard. No-op when there is no current track.
    void refreshPanel(const TgCallbackQuery& cq, int64_t chat_id);

    // Shared IPC helpers: one POST / one GET to the single unified
    // backend over the persistent UDS socket (no fallback, no
    // pre-probes). vcCall posts the dotted contract action with a
    // 30 s budget; vcGet translates "/v1/<action>?chat_id=..." with
    // a 10 s budget.
    IpcResult vcCall(const CommandContext& ctx, const std::string& action,
                     const Json& body);
    IpcResult vcGet(const CommandContext& ctx, const std::string& action);
    // Current track for the chat's session (vc.now_playing), if any.
    bool nowPlaying(int64_t chat_id, Json& np_out, Json& track_out);
    // Mark/unmark the chat as having an active call (for /ac).
    void setCallActive(int64_t chat_id, bool active);
    bool callActive(int64_t chat_id) const;

    // Formatting for contract types (contracts/ipc.json: Track, NowPlaying).
    static std::string fmtTrack(const Json& track);
    static std::string fmtQueue(const Json& data);
    static std::string fmtSeconds(int64_t sec);
    static std::vector<std::string> splitArgs(const std::string& args);
    static std::string lowerStr(std::string s);
    // Extract a target user id: reply, @username (via getChat), or digits.
    std::optional<int64_t> extractUserId(const CommandContext& ctx);

    // --- background work ---
    void backgroundLoop();
    void sweepClean();

    // Handlers: playback / queue.
    void onStart(const CommandContext& ctx);
    // Step 4 listen rooms (Parlay bot.py companion surface).
    void onRoom(const CommandContext& ctx);
    void onRooms(const CommandContext& ctx);
    void cbListenRoom(const TgCallbackQuery& cq, const std::string& token);
    std::string listenRoomCallback(int64_t owner_id, const std::string& kind,
                                   const Json& payload);
    std::string roomUrlFor(const Json& data, const std::string& room_id);
    void sendRoomCard(const CommandContext& ctx, const Json& data);
    // Live TDLib membership/authority for a group user; also caches
    // the fact in the backend for Mini App gateway checks.
    void verifiedGroupFacts(int64_t chat_id, int64_t user_id, bool& member,
                            bool& authority);
    void onHelp(const CommandContext& ctx);
    void onPlay(const CommandContext& ctx);
    void onMix(const CommandContext& ctx);
    void onVolume(const CommandContext& ctx);
    void onRecognize(const CommandContext& ctx);
    void onPause(const CommandContext& ctx);
    void onResume(const CommandContext& ctx);
    void onSkip(const CommandContext& ctx);
    void onPrevious(const CommandContext& ctx);
    void onRequestVote(const CommandContext& ctx);
    void onAutoplaySkip(const CommandContext& ctx);
    void onQueue(const CommandContext& ctx);
    void onStop(const CommandContext& ctx);
    void onLoop(const CommandContext& ctx);
    void onSeek(const CommandContext& ctx);
    void onClear(const CommandContext& ctx);
    void onRestore(const CommandContext& ctx);
    void onRemove(const CommandContext& ctx);
    void onMove(const CommandContext& ctx);
    void onShuffle(const CommandContext& ctx);
    void onPos(const CommandContext& ctx);
    void onJump(const CommandContext& ctx);
    void onSpeed(const CommandContext& ctx);
    void onBass(const CommandContext& ctx);
    void onMute(const CommandContext& ctx);
    void onJoin(const CommandContext& ctx);
    // Live voice (unification step 3): /live join|stop|status|
    // persona|voice|transport and /tem [1-30] over the backend
    // livevoice.* actions. Status is open to everyone; state
    // changes go through canManageVc like /join and /mute.
    void onLive(const CommandContext& ctx);
    void onTem(const CommandContext& ctx);
    // One livevoice.* IPC call for a chat (extra fields merged
    // into the {chat_id} body).
    IpcResult liveCall(const std::string& action, int64_t chat_id,
                       const Json& extra = Json());
    // Rich status card + classic equivalent + styled keyboard
    // from a livevoice status object.
    rich_ui::RichCard liveStatusCard(int64_t chat_id, const Json& data);
    std::string liveStatusHtml(const Json& data);
    InlineKeyboard liveStatusKeyboard(int64_t chat_id, bool running);
    // Persona pick card (30 templates) / transport pick card.
    rich_ui::RichCard livePersonaCard(int64_t chat_id, const Json& data);
    rich_ui::RichCard liveTransportCard(int64_t chat_id, const Json& data);
    // Render a status/persona/transport card as a fresh reply;
    // false (error already replied) on backend failure.
    bool replyLiveStatus(const CommandContext& ctx, int64_t chat_id,
                         const IpcResult& r);
    bool replyLivePersona(const CommandContext& ctx, int64_t chat_id);
    bool replyLiveTransport(const CommandContext& ctx, int64_t chat_id,
                            const IpcResult& r);
    // Play a replied-to (or captioned) Telegram file: download via
    // TDLib, then hand it to the backend with vc.play_file (§3.3).
    // The backend owns playback; the core never claims a play it
    // did not get back as now_playing. Returns false when the
    // download or the backend call fails (and the failure is
    // already reported); true when the file is playing or queued.
    bool playRepliedFile(const CommandContext& ctx,
                         const std::string& file_id,
                         const std::string& title, const std::string& kind, bool force = false);
    // Shared post-play rendering for onPlay and playRepliedFile (the
    // vc.play / vc.play_file response is the same shape): duration-
    // limit stop, call-active marking, last-track bookkeeping, logger
    // line, and the queued vs now-playing card. Replies exactly once.
    // `r` must be ok (the caller reports the backend error itself).
    // `status_msg_id` (> 0) is the in-flight /play status message:
    // the final card is edited into it when it is a text card, or
    // the status is deleted and the existing photo-card path runs.
    // 0 keeps the legacy behaviour (send a fresh card).
    void finishPlay(const CommandContext& ctx, int64_t chat,
                    const IpcResult& r, const std::string& query,
                    bool was_active, const std::string& old_id,
                    int64_t status_msg_id = 0);
    // Final now-playing card for a finished play (see finishPlay):
    // edit the status message into the text card when there is no
    // thumbnail, else drop the status and send the existing card.
    void finishNowPlayingCard(const CommandContext& ctx, int64_t chat,
                              const Json& now,
                              const std::string& state_line,
                              int64_t status_msg_id);
    // vc.play request body (§1.1 + §4.4): the contract fields plus
    // the chat's stored speed/bass, so the backend room carries them
    // on every play (record-only until the Phase 5 DSP).
    // `play_status_id` (> 0) is echoed back by the backend in its
    // PlayProgress events so the core can route them to the right
    // in-flight /play status message; 0 omits the field.
    Json vcPlayBody(int64_t chat, const std::string& query,
                    int64_t requested_by, int64_t play_status_id = 0,
                    bool video = false, bool force = false, bool play_next = false);
    void onReplay(const CommandContext& ctx);
    void onPlayer(const CommandContext& ctx);
    void onLyrics(const CommandContext& ctx);
    // Handlers: search / download / radio / share / engine.
    void onSearch(const CommandContext& ctx);
    // /genre [name|id]: Deezer genre browse (beetube providers/music.js).
    void onGenre(const CommandContext& ctx);
    // Typed collection card (lemonic createSearchResults): fetch
    // search.query type=collection, render tracklist + Play all /
    // Download all, store tracks as the search session.
    bool renderCollectionCard(const TgCallbackQuery& cq,
                              const std::string& kind,
                              const std::string& id);
    void deliverDeezerCollection(const TgCallbackQuery& cq,
                                 const std::string& kind,
                                 const std::string& id,
                                 const std::string& mode);
    void onDownload(const CommandContext& ctx);
    // The blocking download.* POST runs here, on a worker thread —
    // never on the main thread, which must keep pumping TDLib
    // updates so the Cancel button on the progress message is
    // answered mid-download (queue-port Tier 3, item 25; same shape
    // as startPlayWorker). Nothing here touches TDLib or the store:
    // the outcome is handed to the main thread, which renders it
    // (finishDownload) exactly once.
    void startDownloadWorker(CommandContext ctx, std::string action,
                             Json body, std::string query,
                             std::string run_id, int64_t progress_msg);
    // Post-download rendering for onDownload (main thread): outcome
    // edits on the progress message, lossy prompt, file delivery,
    // FX picker. `snap` is the download.progress snapshot when the
    // POST answered with a server run id (have_snap false when the
    // snapshot GET failed or there was no run id).
    void finishDownload(const CommandContext& ctx,
                        const std::string& action,
                        const std::string& query,
                        const std::string& run_id, int64_t progress_msg,
                        const IpcResult& r, const IpcResult& snap,
                        bool have_snap);
    void onRadio(const CommandContext& ctx);
    // Radio lifecycle (§21): /new starts the chat's radio from a
    // station id, /destroy stops it, /manage shows its status card.
    // radio-js tracks listeners/queue/loop only in memory and does
    // not expose them over /v1/radio/status, so /manage shows "—"
    // for those fields.
    void onNewRadio(const CommandContext& ctx);
    void onDestroyRadio(const CommandContext& ctx);
    void onManageRadio(const CommandContext& ctx);
    void onShare(const CommandContext& ctx);
    void onEngine(const CommandContext& ctx);
    // Handlers: playlists.
    void onAddPlaylist(const CommandContext& ctx);
    void onPlaylist(const CommandContext& ctx);
    void onRmPlaylist(const CommandContext& ctx);
    void onPlayPlaylist(const CommandContext& ctx);
    // Handlers: settings / chat settings / autoplay.
    void onPlaymode(const CommandContext& ctx);
    void onSettings(const CommandContext& ctx);
    void onQuality(const CommandContext& ctx);
    void onLang(const CommandContext& ctx);
    void onAdminmode(const CommandContext& ctx);
    void onCmdDelete(const CommandContext& ctx);
    void onCleanmode(const CommandContext& ctx);
    void onThumb(const CommandContext& ctx);
    void onAutoplay(const CommandContext& ctx);
    void onChannelplay(const CommandContext& ctx);
    void onUserbot(const CommandContext& ctx);
    void onClearAss(const CommandContext& ctx);
    void onLeaveAll(const CommandContext& ctx);
    // NoxBeats ensure_assistant: membership check, unban, invite link,
    // assistant joins, approve join request. False = message sent.
    bool ensureAssistant(const CommandContext& ctx, int64_t vc);
    // Generalized ensure for one pool assistant with join
    // recovery (TODO1-B): invite-hash-expired refetch once,
    // join-request self-approve, CHANNELS_TOO_MUCH leave-5-
    // inactive + retry once, flood <=10s sleep+retry same /
    // >10s surface for backend rotation. quiet = no user reply
    // (join-request path; error carries the reason).
    bool ensureAssistantClient(TdLibClient& client, int64_t account_id,
                               int64_t vc, std::string& error,
                               const CommandContext* ctx = nullptr);
    int leaveInactiveChats(TdLibClient& client, int64_t keep_chat,
                           int max_leave);
    void onDownloadSettings(const CommandContext& ctx);
    // Handlers: ML companion (step 6, ml.* via backend broker).
    void onMood(const CommandContext& ctx);
    void onNever(const CommandContext& ctx);
    void onAnchor(const CommandContext& ctx);
    void onAdventurous(const CommandContext& ctx);
    void onWhy(const CommandContext& ctx);
    void onDigest(const CommandContext& ctx);
    void onJournal(const CommandContext& ctx);
    void onFeelLike(const CommandContext& ctx);
    void onListenTo(const CommandContext& ctx);
    void sendMlRecs(int64_t chat_id, int64_t reply_to,
                    const std::string& heading, const Json& data);
    void onMlEvent(const std::string& event, const Json& data);
    // Handlers: named playlists (Parvati/TgMusicBot model, §17).
    void onCreatePlaylist(const CommandContext& ctx);
    void onDeletePlaylist(const CommandContext& ctx);
    void onAddToPlaylist(const CommandContext& ctx);
    void onRemoveFromPlaylist(const CommandContext& ctx);
    void onPlaylistInfo(const CommandContext& ctx);
    void onMyPlaylists(const CommandContext& ctx);
    // Handlers: new Phase 9 commands.
    void onMenu(const CommandContext& ctx);
    void onId(const CommandContext& ctx);
    void onKeyboard(const CommandContext& ctx);
    void onAbout(const CommandContext& ctx);
    void onStatus(const CommandContext& ctx);
    void onNow(const CommandContext& ctx);
    void onRepo(const CommandContext& ctx);
    // Step 5: /compass on|off|reset|delete|count [1-10]|suggestions
    // (Parlay companion-bot command, now on the core bot session).
    void onCompass(const CommandContext& ctx);
    // Handlers: admin / sudo / broadcast / tools.
    void onAuth(const CommandContext& ctx);
    void onAuthlist(const CommandContext& ctx);
    void onAdmincache(const CommandContext& ctx);
    void onRmcache(const CommandContext& ctx);
    void onCleanup(const CommandContext& ctx);
    void onSoulseekChat(const CommandContext& ctx);
    void cbCleanup(const TgCallbackQuery& cq,
                   const std::vector<std::string>& parts);
    // Port group B (items 9-16): profile-audio bare /play, NetEase
    // QR login, file-id cache + cache chat, library browse /
    // maintain / retag, cross-service /resolve, upload/import.
    bool playProfileAudios(const CommandContext& ctx, bool force);
    void onNelogin(const CommandContext& ctx);
    void onSetCacheChat(const CommandContext& ctx);
    void onLibrary(const CommandContext& ctx);
    void onMaintain(const CommandContext& ctx);
    void onRetag(const CommandContext& ctx);
    void onResolve(const CommandContext& ctx);
    void onUpload(const CommandContext& ctx);
    void onImport(const CommandContext& ctx);
    void cbLib(const TgCallbackQuery& cq,
               const std::vector<std::string>& parts);
    void cbUpload(const TgCallbackQuery& cq,
                  const std::vector<std::string>& parts);
    void cbNelogin(const TgCallbackQuery& cq,
                   const std::vector<std::string>& parts);
    std::vector<int64_t> sudoIds();
    void dmSudoers(const std::string& text, const InlineKeyboard& kb);
    // Report a just-sent audio message's file_id to the backend
    // song cache (cache.song.put). Best-effort, never blocks UX.
    void captureFileId(int64_t chat_id, int64_t message_id,
                       const Json& track, int64_t user_id,
                       const std::string& file_path);
    // Inline audio: known cached_file_id, else pre-upload the
    // local file (cache chat, else requester DM + delete) and
    // cache the file_id (music-bot _ensure_cached). "" on failure.
    std::string ensureCachedFileId(const Json& track, int64_t user_id);
    Json inlineCachedAudioResult(const Json& track, const std::string& id,
                                 const std::string& file_id,
                                 const InlineKeyboard& kb);
    // Short callback token -> track id (inline del buttons; raw
    // ids can exceed the 64-byte callback limit).
    std::string mintTrackToken(const std::string& track_id);
    // Post download.prefs to the backend (step 7 wiring: the
    // /download-settings UI previously kept prefs only in the
    // core store, so downloads never saw them). False = backend
    // refused/unreachable; caller must not claim success.
    bool syncDownloadPrefs(int64_t user_id, const std::string& format,
                           bool use_youtube, const std::string& tpl,
                           std::string& error);
    void onScan(const CommandContext& ctx);
    void onShareScan(const CommandContext& ctx);
    void onBlacklist(const CommandContext& ctx);
    void onBlacklisted(const CommandContext& ctx);
    void onAddSudo(const CommandContext& ctx);
    void onListSudo(const CommandContext& ctx);
    void onActiveVc(const CommandContext& ctx);
    void onBroadcast(const CommandContext& ctx);
    void onStopBroadcast(const CommandContext& ctx);
    void onMaintenance(const CommandContext& ctx);
    void onAutoleave(const CommandContext& ctx);
    void onJson(const CommandContext& ctx);
    void onSpeedtest(const CommandContext& ctx);
    void onBug(const CommandContext& ctx);
    void onPrivacy(const CommandContext& ctx);
    void onPing(const CommandContext& ctx);
    void onStreamStats(const CommandContext& ctx);
    void onStats(const CommandContext& ctx);
    void onEval(const CommandContext& ctx);
    void onLogs(const CommandContext& ctx);
    void onLogger(const CommandContext& ctx);
    void onRestart(const CommandContext& ctx);
    // Handlers: RTMP.
    // --- TODO1 group D (optional locales/moderation/etc) ---
    void onModeration(const CommandContext& ctx);
    void onWelcome(const CommandContext& ctx);
    void onNotes(const CommandContext& ctx);
    void onFilters(const CommandContext& ctx);
    void onChatbot(const CommandContext& ctx);
    void onInbox(const CommandContext& ctx);
    void onVoteChat(const CommandContext& ctx);
    void onAntispam(const CommandContext& ctx);
    void onCompanion(const CommandContext& ctx);  // skippage/magic/profanity
    void onProgramme(const CommandContext& ctx);  // Music163 programme
    void onGuest(const CommandContext& ctx);      // Music163 guest info
    // Plain group text hooks: #note, keyword filters, addressed
    // chatbot. True when consumed. (Privacy mode: plain text only
    // reaches the bot when it is admin or privacy is off.)
    bool handlePlainGroupText(const TgMessage& msg);
    // DM chatbot text (when /chatbot on). True when consumed.
    bool handleChatbotText(const TgMessage& msg);
    std::string chatLang(int64_t chat_id);
    std::string trChat(int64_t chat_id, const std::string& key);
    int64_t moderationTarget(const CommandContext& ctx,
                             std::string& rest_args);
    void noteRateDenial(const CommandContext& ctx);  // anti-spam
    bool callbackRateLimited(const TgCallbackQuery& cq);
    void scheduleRevert(int64_t chat_id, const std::string& kind,
                        int seconds);
    void tickReverts();
    static int parseDurationSec(const std::string& s);
    void onSetRtmp(const CommandContext& ctx);
    void onStream(const CommandContext& ctx);
    void onStreamStop(const CommandContext& ctx);
    void onStreamStatus(const CommandContext& ctx);

    const Config& cfg_;
    TelegramSender& tg_;
    IpcClient& ipc_;
    Store& store_;
    TdLibClient& assistant_;
    TdLibDualSession* pool_ = nullptr;
    std::map<int, int64_t> assistant_account_ids_;
    RateLimiter& limiter_;
    std::string bot_username_;
    int64_t bot_id_ = 0;
    int64_t assistant_id_ = 0;  // step 5 membership/activity account
    // Reentrancy guard for reportOwnerError: while an owner
    // notification is in flight, a nested failure only logs.
    bool notifying_owner_ = false;
    std::chrono::steady_clock::time_point boot_time_ =
        std::chrono::steady_clock::now();

    std::vector<Route> routes_;
    std::map<std::string, std::string> aliases_;
    // s-aliases (TgMusicBot SupportsSilence): the alias names whose
    // invocations set CommandContext::silent_success.
    std::set<std::string> silent_aliases_;
    std::map<std::string, std::pair<std::string, bool>> channel_cmds_;

    // Settings cache (Q7): one snapshot per chat, fetched from the
    // backend over UDS. live=true means the snapshot came from the
    // backend (fetch or write-through); live=false means locked
    // defaults (or a stale snapshot) served while the backend is
    // down. Live entries are fresh for 60 s; non-live entries for
    // 5 s, so a down backend is re-probed promptly without spamming
    // a connect per reply.
    struct SettingsCacheEntry {
        ui_texts::ChatSettings settings;
        std::chrono::steady_clock::time_point fetched_at;
        bool live = false;
    };
    std::mutex settings_mu_;
    std::map<int64_t, SettingsCacheEntry> settings_cache_;

    // Clean-mode deletion queue: (chat, message, delete_at).
    struct PendingDelete {
        int64_t chat;
        int64_t message;
        std::chrono::steady_clock::time_point at;
    };
    std::mutex clean_mu_;
    std::vector<PendingDelete> clean_queue_;

    // RTMP streams: chat -> child pid + log path.
    struct RtmpStream {
        pid_t pid = 0;
        std::string log_path;
        std::chrono::steady_clock::time_point started;
        std::string what;  // query/title being streamed (status card)
    };
    std::mutex rtmp_mu_;
    std::map<int64_t, RtmpStream> rtmp_streams_;

    // Broadcast state (§18): onBroadcast runs synchronously, so the
    // cancel button works through these flags — pl:bcast:cancel sets
    // bcast_cancel_ and the fan-out loop stops at the next target.
    std::atomic<bool> bcast_running_{false};
    std::atomic<bool> bcast_cancel_{false};

    // Recent command log for /logs (last 100 lines, in-memory).
    std::mutex log_mu_;
    std::vector<std::string> recent_log_;

    // Main-thread work queue (see the file header note): outbound
    // Telegram work queued from the background sweeper and backend
    // events, drained by processPendingWork() on the main thread.
    std::mutex work_mu_;
    std::vector<std::function<void()>> pending_work_;
    // In-flight /play status messages (chat -> PlayStatus), main
    // thread only: set by sendPlayStatus, edited by onPlayProgress /
    // editPlayStatus, cleared by the play's completion. One entry
    // per chat — a second /play replaces the first's registration,
    // and its events are routed by play_status_id, so a stale play
    // can never edit the newer play's message.
    struct PlayStatus {
        int64_t message_id = 0;
        int64_t last_edit_us = 0;
        std::string last_text;
        std::string pending_text;
        InlineKeyboard pending_kb;
        bool has_pending = false;
    };
    std::map<int64_t, PlayStatus> play_status_;
    std::map<int64_t, std::string> playnow_handled_;
    // Last voice error rendered per chat (text, epoch seconds).
    // Backend emits VoiceError AND returns the vc.play IPC error;
    // without this the user gets two error bubbles for one failure
    // (live 2026-12-12). Main thread only.
    std::map<int64_t, std::pair<std::string, int64_t>> last_voice_error_;
    // Pending duplex JoinRequests, drained by processPendingWork().
    struct PendingJoin {
        int64_t chat_id = 0;
        std::string local_sdp;
        bool video = false;
        std::shared_ptr<std::promise<Json>> done;
    };
    std::mutex joins_mu_;
    std::vector<PendingJoin> pending_joins_;

    // group_call_id -> chat_id, recorded at joinVideoChat time
    // so assistant updateGroupCallParticipant updates can be
    // routed to the chat they belong to (live-voice speaker
    // detection). Main thread only.
    std::map<int32_t, int64_t> group_call_chats_;
    std::map<int64_t, int64_t> vc_participant_count_;
    std::map<int64_t, int64_t> vc_empty_since_;
    std::mutex vc_empty_mu_;  // guards both maps (detached thread)
    std::mutex vote_mu_;      // atomic vote claim in cbVote
    // Owned by TDLib pump; workers only read their atomic stop flag.
    std::map<std::pair<int64_t,int64_t>, std::pair<std::shared_ptr<std::atomic<bool>>,std::string>> stats_views_;
    // user_id -> display name cache for participant feed
    // (getUserMention is a TDLib round-trip; speaking toggles
    // must not pay it every time).
    std::map<int64_t, std::string> live_user_names_;
    // Profile-audio cache (item 9, TgMusicBot profile_audio.go):
    // user -> (tracks, expiry); 30 min with tracks, 5 min empty,
    // flood-wait backoff in profile_retry_at_. Main thread only.
    struct ProfileCacheEntry {
        std::vector<ProfileAudio> tracks;
        std::chrono::steady_clock::time_point expires;
    };
    std::map<int64_t, ProfileCacheEntry> profile_cache_;
    std::chrono::steady_clock::time_point profile_retry_at_{};
    // NetEase QR login session (item 11): one at a time; the poll
    // worker only does IPC and enqueues caption edits.
    struct NeloginSession {
        std::string unikey;
        int64_t chat_id = 0;
        int64_t message_id = 0;
        int64_t user_id = 0;
        std::string nickname;
        std::atomic<bool> cancel{false};
    };
    std::shared_ptr<NeloginSession> nelogin_;
    // Inline cache-on-tap guards (music-bot _ensure_cached):
    // in-flight track ids + failure TTL. Main thread only.
    std::set<std::string> inline_cache_inflight_;
    std::map<std::string, std::chrono::steady_clock::time_point>
        inline_cache_failures_;
    // TODO1-D state (main thread only): timed pause/mute reverts
    // (chat -> (kind, deadline)), callback dedupe/budget, anti-spam
    // rate-denial windows (user -> denial timestamps).
    std::map<int64_t, std::pair<std::string,
             std::chrono::steady_clock::time_point>> reverts_;
    std::map<std::string, std::chrono::steady_clock::time_point>
        cb_last_;
    std::map<std::string, std::vector<
             std::chrono::steady_clock::time_point>> cb_budget_;
    std::map<int64_t, std::vector<
             std::chrono::steady_clock::time_point>> spam_denials_;
    std::atomic<bool> bg_stop_{false};
    std::thread bg_thread_;
    WorkerGroup workers_;
    std::mutex worker_wait_mu_;
    std::condition_variable worker_wait_cv_;
    bool waitForShutdown(std::chrono::seconds duration);
};

}  // namespace parlay
