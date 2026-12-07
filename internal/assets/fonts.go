package assets

import (
	"embed"
	"sync"

	"gioui.org/font"
	"gioui.org/font/gofont"
	"gioui.org/font/opentype"
)

//go:embed fonts/*.ttf
var embeddedFonts embed.FS

// PrimaryTypeface is the embedded Fira Code monospace typeface used across the GUI.
const PrimaryTypeface font.Typeface = "Fira Code"

var (
	fontOnce       sync.Once
	fontCollection []font.FontFace
)

// FontCollection parses and caches the embedded Fira Code font weights,
// appending Go fallback faces for any missing Unicode glyphs.
func FontCollection() []font.FontFace {
	fontOnce.Do(func() {
		specs := []struct {
			file   string
			weight font.Weight
		}{
			{"fonts/FiraCode-Regular.ttf", font.Normal},
			{"fonts/FiraCode-Medium.ttf", font.Medium},
			{"fonts/FiraCode-SemiBold.ttf", font.SemiBold},
			{"fonts/FiraCode-Bold.ttf", font.Bold},
		}

		for _, sp := range specs {
			raw, err := embeddedFonts.ReadFile(sp.file)
			if err != nil {
				continue
			}
			faces, err := opentype.ParseCollection(raw)
			if err != nil || len(faces) == 0 {
				continue
			}
			for _, f := range faces {
				f.Font.Typeface = PrimaryTypeface
				f.Font.Weight = sp.weight
				f.Font.Style = font.Regular
				fontCollection = append(fontCollection, f)
			}
		}

		// Keep Go fallback faces after Fira Code in case of rare symbols
		fontCollection = append(fontCollection, gofont.Collection()...)
	})
	return fontCollection
}
