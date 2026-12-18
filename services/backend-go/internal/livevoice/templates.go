package livevoice

import (
	"fmt"
	"strings"
)

// Selectable voice presets for the live AI (voice/templates.py):
// Gemini prebuilt voices + Hindi persona.
//
// Each preset pairs one of the 30 Gemini Live native-audio
// prebuilt HD voices with a shared Hindi-only persona (system
// instruction). Selecting a preset changes how the AI sounds
// while keeping every session Hindi-only. Presets are addressed
// by a 1-based number so an operator can switch on demand with a
// short command (e.g. /tem 7).
//
// The persona is deliberately generic (one warm, friendly
// assistant) so all 30 voices are usable without inventing 30
// distinct characters. The Label per voice is Google's own
// descriptor for that voice; Gender is display metadata only
// (the voice, not the persona, determines how it sounds).

// HindiRule is the shared Hindi-only directive appended to every
// persona. Native-audio Gemini models take their spoken language
// from the system instruction, so stating the constraint
// explicitly (and forbidding a fallback) is what keeps replies
// Hindi.
const HindiRule = " Tum hamesha sirf Hindi mein jawab doge. Har haal mein Hindi mein bolo, " +
	"kisi bhi doosri bhasha (English ya koi aur) mein mat bolo, chahe user " +
	"kisi aur bhasha mein baat kare. Koi fallback nahi."

// DefaultPersona is the one generic, friendly persona shared by
// every voice.
const DefaultPersona = "Tum ek garmjoshi bhare, dostana aur madadgaar saathi ho. Natural, insaani " +
	"andaaz mein baat karo, chhote aur saaf jawab do, aur baat-cheet ko sehaj " +
	"aur apnepan bhara rakho."

// VoiceTemplate is one selectable preset: a prebuilt voice plus
// the shared Hindi persona.
type VoiceTemplate struct {
	Key     string
	Label   string // Google's character descriptor, e.g. "Warm"
	Voice   string // prebuilt Gemini Live voice name
	Gender  string // "Female" or "Male" (display metadata only)
	Persona string
}

// SystemInstruction is the persona with the Hindi-only rule
// appended.
func (t VoiceTemplate) SystemInstruction() string {
	return t.Persona + HindiRule
}

func voiceTemplate(label, name, gender string) VoiceTemplate {
	return VoiceTemplate{
		Key:     strings.ToLower(name),
		Label:   label,
		Voice:   name,
		Gender:  gender,
		Persona: DefaultPersona,
	}
}

// Templates are all 30 Gemini Live prebuilt HD voices. Sulafat
// (Warm, female) is first so the default preset is a warm female
// voice.
var Templates = []VoiceTemplate{
	voiceTemplate("Warm", "Sulafat", "Female"),
	voiceTemplate("Bright", "Zephyr", "Female"),
	voiceTemplate("Upbeat", "Puck", "Male"),
	voiceTemplate("Informative", "Charon", "Male"),
	voiceTemplate("Firm", "Kore", "Female"),
	voiceTemplate("Excitable", "Fenrir", "Male"),
	voiceTemplate("Youthful", "Leda", "Female"),
	voiceTemplate("Firm", "Orus", "Male"),
	voiceTemplate("Breezy", "Aoede", "Female"),
	voiceTemplate("Easy-going", "Callirrhoe", "Female"),
	voiceTemplate("Bright", "Autonoe", "Female"),
	voiceTemplate("Breathy", "Enceladus", "Male"),
	voiceTemplate("Clear", "Iapetus", "Male"),
	voiceTemplate("Easy-going", "Umbriel", "Male"),
	voiceTemplate("Smooth", "Algieba", "Male"),
	voiceTemplate("Smooth", "Despina", "Female"),
	voiceTemplate("Clear", "Erinome", "Female"),
	voiceTemplate("Gravelly", "Algenib", "Male"),
	voiceTemplate("Informative", "Rasalgethi", "Male"),
	voiceTemplate("Upbeat", "Laomedeia", "Female"),
	voiceTemplate("Soft", "Achernar", "Female"),
	voiceTemplate("Firm", "Alnilam", "Male"),
	voiceTemplate("Even", "Schedar", "Male"),
	voiceTemplate("Mature", "Gacrux", "Female"),
	voiceTemplate("Forward", "Pulcherrima", "Female"),
	voiceTemplate("Friendly", "Achird", "Male"),
	voiceTemplate("Casual", "Zubenelgenubi", "Male"),
	voiceTemplate("Gentle", "Vindemiatrix", "Female"),
	voiceTemplate("Lively", "Sadachbia", "Male"),
	voiceTemplate("Knowledgeable", "Sadaltager", "Male"),
}

// DefaultTemplateIndex is the 1-based default preset.
const DefaultTemplateIndex = 1

// TemplateCount is how many presets are available.
func TemplateCount() int { return len(Templates) }

// GetTemplate returns the preset for a 1-based index. It errors
// when the index is outside 1..TemplateCount().
func GetTemplate(index int) (VoiceTemplate, error) {
	if index < 1 || index > len(Templates) {
		return VoiceTemplate{}, fmt.Errorf("template must be from 1 to %d", len(Templates))
	}
	return Templates[index-1], nil
}

// FindTemplate resolves a voice name or template key
// (case-insensitive) to its 1-based index; ok=false when no
// preset matches.
func FindTemplate(name string) (int, bool) {
	name = strings.ToLower(strings.TrimSpace(name))
	for i, t := range Templates {
		if t.Key == name {
			return i + 1, true
		}
	}
	return 0, false
}

// DescribeTemplates is a one-line-per-preset summary for
// operator messages.
func DescribeTemplates() string {
	lines := make([]string, len(Templates))
	for i, t := range Templates {
		lines[i] = fmt.Sprintf("%d. %s (%s) — %s", i+1, t.Label, t.Voice, t.Gender)
	}
	return strings.Join(lines, "\n")
}
