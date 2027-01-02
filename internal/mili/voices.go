package mili

import (
	"github.com/everyx/legado-tts/internal/voiceid"
	"github.com/everyx/legado-tts/internal/voices"
)

// VoiceEntries maps base mili voice names to legado /voices DTOs with the mili- prefix.
func VoiceEntries(base []string) []voices.Voice {
	out := make([]voices.Voice, 0, len(base))
	for _, name := range base {
		gender := ""
		switch name {
		case "suqing", "linxi":
			gender = "Female"
		case "luchuan":
			gender = "Male"
		}
		out = append(out, voices.Voice{
			ShortName:          voiceid.Mili(name),
			Gender:             gender,
			Locale:             "zh-CN",
			FriendlyName:       voiceid.Mili(name),
			ContentCategories:  []string{"General"},
			VoicePersonalities: []string{},
		})
	}
	return out
}
