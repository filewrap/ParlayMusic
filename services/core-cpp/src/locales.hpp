// locales.hpp — TODO1 group D: 13-language locale table.
//
// Source shape: NoxBeats strings/{ar,de,en,es,fr,hi,ja,my,pa,pt,ru,
// tr,zh}.json (MIT) + Tina/Yukki/Parvati en/hi/ar/tr pickers. The
// strings here are Parlay's own translations of the core control
// surface (pause/resume/mute/lang/welcome/moderation verdicts), NOT a
// copy of any upstream string file. Honest limit: the full ui_texts
// catalogue (~3k lines of cards) is not translated; keys missing here
// fall back to English, and /lang says so. Adding a key = one row.
#pragma once

#include <string>
#include <vector>

namespace parlay {
namespace locales {

// The 13 shipped codes (NoxBeats set), English first (fallback).
inline const std::vector<std::string>& codes() {
    static const std::vector<std::string> k = {
        "en", "ar", "de", "es", "fr", "hi", "ja",
        "my", "pa", "pt", "ru", "tr", "zh"};
    return k;
}

inline bool supported(const std::string& code) {
    for (const auto& c : codes())
        if (c == code) return true;
    return false;
}

inline std::string name(const std::string& code) {
    if (code == "ar") return "العربية";
    if (code == "de") return "Deutsch";
    if (code == "es") return "Español";
    if (code == "fr") return "Français";
    if (code == "hi") return "हिन्दी";
    if (code == "ja") return "日本語";
    if (code == "my") return "မြန်မာ";
    if (code == "pa") return "ਪੰਜਾਬੀ";
    if (code == "pt") return "Português";
    if (code == "ru") return "Русский";
    if (code == "tr") return "Türkçe";
    if (code == "zh") return "中文";
    return "English";
}

struct Row {
    const char* key;
    const char* en;
    const char* ar;
    const char* de;
    const char* es;
    const char* fr;
    const char* hi;
    const char* ja;
    const char* my;
    const char* pa;
    const char* pt;
    const char* ru;
    const char* tr;
    const char* zh;
};

inline const std::vector<Row>& rows() {
    static const std::vector<Row> k = {
        {"paused", "Paused.", "تم الإيقاف مؤقتًا.", "Pausiert.",
         "Pausado.", "En pause.", "रोक दिया गया।", "一時停止しました。",
         "ခဏရပ်ထားသည်။", "ਰੋਕ ਦਿੱਤਾ ਗਿਆ।", "Pausado.",
         "Пауза.", "Duraklatıldı.", "已暂停。"},
        {"resumed", "Resumed.", "تم الاستئناف.", "Fortgesetzt.",
         "Reanudado.", "Repris.", "फिर से चालू।", "再開しました。",
         "ပြန်စတင်သည်။", "ਫਿਰ ਚਾਲੂ।", "Retomado.",
         "Продолжено.", "Devam ediliyor.", "已继续。"},
        {"muted", "Muted.", "تم كتم الصوت.", "Stummgeschaltet.",
         "Silenciado.", "Son coupé.", "म्यूट कर दिया।",
         "ミュートしました。", "အသံပိတ်ထားသည်။", "ਮਿਊਟ ਕਰ ਦਿੱਤਾ।",
         "Silenciado.", "Звук выключен.", "Sessize alındı.",
         "已静音。"},
        {"unmuted", "Unmuted.", "تم إلغاء الكتم.", "Ton an.",
         "Sonido activado.", "Son rétabli.", "म्यूट हटा दिया।",
         "ミュート解除しました。", "အသံဖွင့်ထားသည်။",
         "ਮਿਊਟ ਹਟਾ ਦਿੱਤਾ।", "Som ativado.", "Звук включён.",
         "Ses açıldı.", "已取消静音。"},
        {"nothing_playing", "Nothing is playing.",
         "لا شيء يعمل الآن.", "Es spielt nichts.",
         "No se está reproduciendo nada.", "Rien ne joue.",
         "कुछ नहीं चल रहा।", "何も再生していません。",
         "ဘာမှမဖွင့်ထားပါ။", "ਕੁਝ ਨਹੀਂ ਚੱਲ ਰਿਹਾ।",
         "Nada está tocando.", "Ничего не играет.",
         "Hiçbir şey çalmıyor.", "没有正在播放的内容。"},
        {"now_playing", "Now playing", "يعمل الآن", "Läuft jetzt",
         "Reproduciendo ahora", "En cours de lecture",
         "अभी चल रहा है", "再生中", "ယခုဖွင့်နေသည်",
         "ਹੁਣ ਚੱਲ ਰਿਹਾ ਹੈ", "Tocando agora", "Сейчас играет",
         "Şimdi çalıyor", "正在播放"},
        {"lang_set", "Language set to {name}.",
         "تم تعيين اللغة إلى {name}.", "Sprache: {name}.",
         "Idioma: {name}.", "Langue : {name}.",
         "भाषा {name} कर दी गई।", "言語を{name}に設定しました。",
         "ဘာသာစကား {name} သတ်မှတ်ပြီးပါပြီ။",
         "ਭਾਸ਼ਾ {name} ਕਰ ਦਿੱਤੀ ਗਈ।", "Idioma: {name}.",
         "Язык: {name}.", "Dil {name} olarak ayarlandı.",
         "语言已设为{name}。"},
        {"welcome", "Welcome, {user}!", "مرحبًا، {user}!",
         "Willkommen, {user}!", "¡Bienvenido, {user}!",
         "Bienvenue, {user} !", "स्वागत है, {user}!",
         "ようこそ、{user}さん！", "ကြိုဆိုပါတယ်၊ {user}!",
         "ਜੀ ਆਇਆਂ ਨੂੰ, {user}!", "Bem-vindo, {user}!",
         "Добро пожаловать, {user}!", "Hoş geldin, {user}!",
         "欢迎，{user}！"},
        {"admin_only", "Admins only.", "للمشرفين فقط.",
         "Nur für Admins.", "Solo administradores.",
         "Réservé aux admins.", "सिर्फ़ एडमिन के लिए।",
         "管理者のみです。", "အက်ဒမင်များအတွက်သာ။",
         "ਸਿਰਫ਼ ਐਡਮਿਨ ਲਈ।", "Somente administradores.",
         "Только для админов.", "Yalnızca yöneticiler.",
         "仅限管理员。"},
        {"banned", "Banned {user}.", "تم حظر {user}.",
         "{user} wurde gebannt.", "{user} expulsado (ban).",
         "{user} banni.", "{user} को बैन कर दिया।",
         "{user}をBANしました。", "{user} ကို ပိတ်ပင်လိုက်သည်။",
         "{user} ਨੂੰ ਬੈਨ ਕਰ ਦਿੱਤਾ।", "{user} banido.",
         "{user} заблокирован.", "{user} yasaklandı.",
         "已封禁 {user}。"},
        {"kicked", "Kicked {user}.", "تم طرد {user}.",
         "{user} wurde entfernt.", "{user} expulsado.",
         "{user} expulsé.", "{user} को निकाल दिया।",
         "{user}を退出させました。", "{user} ကို ထုတ်လိုက်သည်။",
         "{user} ਨੂੰ ਕੱਢ ਦਿੱਤਾ।", "{user} removido.",
         "{user} исключён.", "{user} çıkarıldı.",
         "已移出 {user}。"},
        {"warned", "Warned {user} ({count}/3).",
         "تم تحذير {user} ({count}/3).",
         "{user} verwarnt ({count}/3).",
         "{user} advertido ({count}/3).",
         "{user} averti ({count}/3).",
         "{user} को चेतावनी ({count}/3)।",
         "{user}に警告 ({count}/3)。",
         "{user} ကို သတိပေးသည် ({count}/3)။",
         "{user} ਨੂੰ ਚੇਤਾਵਨੀ ({count}/3)।",
         "{user} advertido ({count}/3).",
         "Предупреждение {user} ({count}/3).",
         "{user} uyarıldı ({count}/3).",
         "已警告 {user}（{count}/3）。"},
    };
    return k;
}

// tr(code, key): the localized string, English fallback for an
// unknown code or key (never empty for a known key).
inline std::string tr(const std::string& code, const std::string& key) {
    for (const auto& r : rows()) {
        if (key != r.key) continue;
        const char* v = r.en;
        if (code == "ar") v = r.ar;
        else if (code == "de") v = r.de;
        else if (code == "es") v = r.es;
        else if (code == "fr") v = r.fr;
        else if (code == "hi") v = r.hi;
        else if (code == "ja") v = r.ja;
        else if (code == "my") v = r.my;
        else if (code == "pa") v = r.pa;
        else if (code == "pt") v = r.pt;
        else if (code == "ru") v = r.ru;
        else if (code == "tr") v = r.tr;
        else if (code == "zh") v = r.zh;
        return v;
    }
    return key;
}

}  // namespace locales
}  // namespace parlay
