// tg_types.hpp — plain Telegram message shapes (no transport).
//
// These structs are the dispatcher's view of a Telegram update: the
// message, callback query, inline query and member update the core
// routes, plus the two keyboard shapes. They carry no Bot API or
// TDLib behaviour — the transport lives behind the TelegramSender
// interface (dispatcher.hpp), implemented over the TDLib bot session
// (TdLibTelegramSender). Moved here from the deleted telegram_api.hpp
// (Phase 2, Wave 2) so ui_texts.hpp (keyboard builders) and the
// dispatcher share them without depending on a deleted HTTP client.
#pragma once

#include <cstdint>
#include <string>
#include <vector>

namespace parlay {

struct TgUser {
    int64_t id = 0;
    std::string first_name;
    std::string last_name;
    std::string username;
    bool is_bot = false;
};

struct TgChat {
    int64_t id = 0;
    std::string type;  // "private" | "group" | "supergroup" | "channel"
    std::string title;
};

struct TgMessage {
    int64_t message_id = 0;
    TgUser from;
    TgChat chat;
    std::string text;
    bool has_text = false;
    // Reply target (for /auth, /bug, broadcast source).
    int64_t reply_to_message_id = 0;
    // Forum topic / message thread id (daslui /id thread, TODO1-D);
    // 0 = not in a thread. TDLib message.message_thread_id.
    int64_t thread_id = 0;
    int64_t reply_from_id = 0;
    bool has_reply_to = false;
    // Service events (NoxBeats on_new_members / on_video_chat).
    std::vector<TgUser> new_chat_members;
    bool video_chat_started = false;
    bool video_chat_ended = false;
    // Media on the message itself (audio sent with a /play caption).
    bool has_media = false;
    std::string media_file_id;
    std::string media_file_unique_id;  // stable id for share feedback (§22)
    std::string media_kind;   // audio|video|voice|video_note|document
    std::string media_title;  // audio title / file name, when present
    // Media on the replied-to message (for /play from a reply).
    bool has_reply_media = false;
    std::string reply_media_file_id;
    std::string reply_media_file_unique_id;
    std::string reply_media_kind;   // audio|video|voice|video_note|document
    std::string reply_media_title;  // audio title / file name, when present
};

// TDLib buttonStyle{Default,Primary,Danger,Success,Link} (DESIGN-UNIFY
// §4 step 1). Semantic mapping, applied to EVERY keyboard the bot emits
// (tdButton / rich inlineButtonJson always emit a style — no plain
// buttons): Primary = main action (play/pause/resume/pick),
// Success = confirm/join/enable, Danger = stop/leave/delete/cancel,
// Link = URL/share/copy, Default = everything else.
enum class ButtonStyle { Default, Primary, Danger, Success, Link };

inline const char* buttonStyleName(ButtonStyle s) {
    switch (s) {
        case ButtonStyle::Primary: return "buttonStylePrimary";
        case ButtonStyle::Danger: return "buttonStyleDanger";
        case ButtonStyle::Success: return "buttonStyleSuccess";
        case ButtonStyle::Link: return "buttonStyleLink";
        case ButtonStyle::Default: return "buttonStyleDefault";
    }
    return "buttonStyleDefault";
}

// One inline-keyboard button. Exactly one of callback_data / url /
// switch_inline_query / copy_text is set; the others stay empty.
// copy_text is a client-side copy button (NoxBeats Button.copy_text):
// tapping it copies the text, it produces no callback query.
// style/icon: style defaults to Default, which the emitter resolves
// through semanticButtonStyle() below so legacy call sites still get
// the semantic colour; an explicit non-Default style always wins.
// icon_custom_emoji_id is the TDLib inlineKeyboardButton icon (0 =
// none; no production button sets one yet — no custom-emoji ids are
// configured, and inventing ids would render broken icons).
struct InlineButton {
    std::string text;
    std::string callback_data;       // callback_data=...
    std::string url;                 // url=...
    std::string switch_inline_query; // switch_inline_query=...
    std::string copy_text;           // copy_text=... (client-side copy)
    bool switch_current_chat = false;  // ..._current_chat variant
    bool has_switch = false;           // switch_inline_query is set
    ButtonStyle style = ButtonStyle::Default;
    int64_t icon_custom_emoji_id = 0;

    InlineButton styled(ButtonStyle s, int64_t icon = 0) const {
        InlineButton b = *this;
        b.style = s;
        if (icon != 0) b.icon_custom_emoji_id = icon;
        return b;
    }
    static InlineButton callback(const std::string& text,
                                 const std::string& data,
                                 ButtonStyle style = ButtonStyle::Default) {
        InlineButton b;
        b.text = text;
        b.callback_data = data;
        b.style = style;
        return b;
    }
    static InlineButton link(const std::string& text, const std::string& u,
                             ButtonStyle style = ButtonStyle::Link) {
        InlineButton b;
        b.text = text;
        b.url = u;
        b.style = style;
        return b;
    }
    // Copy button: tapping it copies `copy` to the clipboard; no
    // callback query is produced, so no handler is needed for it.
    static InlineButton copy(const std::string& text,
                             const std::string& copy,
                             ButtonStyle style = ButtonStyle::Link) {
        InlineButton b;
        b.text = text;
        b.copy_text = copy;
        b.style = style;
        return b;
    }
    // switch_inline_query button; current_chat=true -> the
    // switch_inline_query_current_chat variant (stays in this chat).
    static InlineButton switchInline(const std::string& text,
                                     const std::string& query,
                                     bool current_chat,
                                     ButtonStyle style = ButtonStyle::Default) {
        InlineButton b;
        b.text = text;
        b.switch_inline_query = query;
        b.switch_current_chat = current_chat;
        b.has_switch = true;
        b.style = style;
        return b;
    }
};

// Semantic style for a button whose builder left style=Default.
// Pure and total: every button the bot emits resolves to a style.
// Matching is on whole callback segments / label words so e.g.
// "pl:queue:del:..." is Danger but "pl:dl:go:..." is Success and a
// track title containing "Stop" in a delete row stays Danger via its
// callback, never via its label alone when a callback exists.
inline ButtonStyle semanticButtonStyle(const InlineButton& b) {
    if (b.style != ButtonStyle::Default) return b.style;
    if (!b.url.empty() || !b.copy_text.empty()) return ButtonStyle::Link;
    auto lower = [](std::string v) {
        for (char& c : v)
            if (c >= 'A' && c <= 'Z') c = static_cast<char>(c - 'A' + 'a');
        return v;
    };
    auto hasSegment = [](const std::string& hay, const char* seg) {
        std::string needle = std::string(":") + seg + ":";
        return hay.find(needle) != std::string::npos ||
               hay.rfind(std::string(":") + seg) ==
                   hay.size() - std::string(seg).size() - 1;
    };
    std::string cb = lower(b.callback_data);
    std::string label = lower(b.text);
    if (!cb.empty()) {
        for (const char* v : {"stop", "leave", "delete", "del", "remove",
                              "cancel", "ban", "kick", "destroy", "clear",
                              "dislike", "unmute-off"})
            if (hasSegment(cb, v)) return ButtonStyle::Danger;
        // Confirm-style verdicts: pl:del:yes / pl:lossy:yes delete.
        if ((cb.rfind("pl:del:", 0) == 0 || cb.rfind("pl:lossy:", 0) == 0) &&
            hasSegment(cb, "yes"))
            return ButtonStyle::Danger;
        for (const char* v : {"join", "confirm", "yes", "go", "retry",
                              "enable", "add", "save", "like", "vote"})
            if (hasSegment(cb, v)) return ButtonStyle::Success;
        for (const char* v : {"play", "pause", "resume", "force", "start",
                              "replay", "restart"})
            if (hasSegment(cb, v)) return ButtonStyle::Primary;
        // Search picks (pl:search:<n>:...) are the main action.
        if (cb.rfind("pl:search:", 0) == 0 &&
            cb.find(":page:") == std::string::npos)
            return ButtonStyle::Primary;
        if (cb == "pl:help:main" || cb == "pl:start")
            return ButtonStyle::Primary;
    }
    // Label fallback (switch-inline buttons, no-callback buttons).
    auto labelHas = [&label](const char* w) {
        return label.find(w) != std::string::npos;
    };
    if (labelHas("share") || labelHas("copy")) return ButtonStyle::Link;
    if (labelHas("stop") || labelHas("leave") || labelHas("delete") ||
        labelHas("cancel") || labelHas("turn off"))
        return ButtonStyle::Danger;
    if (labelHas("join") || labelHas("turn on") || labelHas("confirm"))
        return ButtonStyle::Success;
    if (labelHas("play") || labelHas("pause") || labelHas("resume"))
        return ButtonStyle::Primary;
    return ButtonStyle::Default;
}

using InlineKeyboard = std::vector<std::vector<InlineButton>>;

// Persistent reply keyboard (beetube / rustify §14). Rows are plain
// button labels; resize_keyboard is always true in Parlay.
struct ReplyKeyboard {
    std::vector<std::vector<std::string>> rows;
    bool resize = true;
    bool one_time = false;
};

struct TgCallbackQuery {
    std::string id;
    TgUser from;
    // The message the button sits on (absent for inline-mode buttons).
    int64_t chat_id = 0;
    int64_t message_id = 0;
    bool has_message = false;
    std::string data;  // callback_data, "pl:..." namespace (§1)
};

// updateNewChosenInlineResult: the user sent one inline result.
// inline_message_id is empty unless the result carried a keyboard
// (Telegram only then allows editing the sent message) — the
// chosen-result media upgrade (lemonic chosen_inline_result.ts)
// needs it.
struct TgChosenInlineResult {
    TgUser from;
    std::string query;
    std::string result_id;
    std::string inline_message_id;
};

struct TgInlineQuery {
    std::string id;
    TgUser from;
    std::string query;     // raw query text ("" = hint)
    std::string offset;    // pagination offset (unused: one page)
    std::string chat_type; // "sender"|"private"|"group"|"supergroup"|"channel"
};

// Bot status change in a chat (my_chat_member update): used for the
// demotion goodbye (UI_INVENTORY.md §2) — the bot notices when it loses
// admin rights and leaves.
struct TgChatMemberUpdate {
    int64_t chat_id = 0;
    int64_t user_id = 0;  // the member whose status changed
    std::string old_status;  // e.g. "administrator"
    std::string new_status;  // e.g. "member"
    // Step 5 (membership audit, Parlay membership/watcher.py):
    // who performed the change (updateChatMember.actor_user_id;
    // 0 = Telegram did not carry one) and display names resolved
    // by the update translation layer. Empty = unknown.
    int64_t actor_user_id = 0;
    std::string actor_name;
    std::string chat_title;
};

// Step 5 (VC activity, Parlay activity.py): one updateGroupCall /
// updateChatVideoChat observation on the assistant session.
// group_call_id is TDLib's int32 call id (0 = no call).
struct TgGroupCallUpdate {
    int64_t chat_id = 0;  // 0 when the update does not name a chat
    int64_t group_call_id = 0;
    bool is_active = false;
    bool is_joined = false;  // assistant is a participant
    bool joined_known = false;  // false: update does not say
    int64_t participant_count = 0;
    std::string title;
};

// Step 5: one updateGroupCallParticipant observation (the
// assistant's own participant row drives joined/media_revoked).
struct TgGroupCallParticipantUpdate {
    int64_t group_call_id = 0;
    int64_t user_id = 0;
    bool is_current_user = false;
    bool is_muted_for_all_users = false;
    bool can_unmute_self = true;
};

struct TgUpdate {
    int64_t update_id = 0;
    TgMessage message;  // only message updates are consumed today
    bool has_message = false;
    TgCallbackQuery callback;
    bool has_callback_query = false;
    TgChatMemberUpdate my_chat_member;
    bool has_my_chat_member = false;
    TgInlineQuery inline_query;
    bool has_inline_query = false;
};

}  // namespace parlay
