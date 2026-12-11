package voice

import "testing"

func TestParseKnowsTheCommandsAndLeavesTheRestToTheAgent(t *testing.T) {
	sites := siteMatcher{domains: []string{"ejemplo.com", "tienda.ejemplo.com", "dcimorra.es"}}
	cases := []struct {
		said   string
		kind   intentKind
		domain string
		text   string
	}{
		{"Para.", intentStop, "", ""},
		{"¿Cómo va?", intentStatus, "", ""},
		{"Léeme la última respuesta", intentRepeat, "", ""},
		{"Nueva conversación en ejemplo.com: añade un botón «Comprar»", intentNew, "ejemplo.com", "añade un botón «Comprar»"},
		{"Nueva conversación en ejemplo punto com y revisa los logs", intentNew, "ejemplo.com", "revisa los logs"},
		{"nueva conversación sobre tienda ejemplo com que mire el carrito", intentNew, "tienda.ejemplo.com", "mire el carrito"},
		{"Nueva conversación: ¿cuánto disco queda?", intentNew, "", "¿cuánto disco queda?"},
		{"Habla con dcimorra", intentSwitch, "dcimorra.es", ""},
		{"Cambia a la conversación de la casa", intentSwitch, "", ""},
		{"Para el despliegue de ejemplo y mira por qué falla", intentSay, "", "Para el despliegue de ejemplo y mira por qué falla"},
		{"Sube la versión", intentSay, "", "Sube la versión"},
	}
	for _, c := range cases {
		got := parse(c.said, sites)
		if got.kind != c.kind || got.domain != c.domain || got.text != c.text {
			t.Errorf("%q: got %+v, want kind %d domain %q text %q", c.said, got, c.kind, c.domain, c.text)
		}
	}
}

func TestSpokenReadsTheVoiceLineOrTheFirstSentences(t *testing.T) {
	if got := spoken("Voz: He subido la versión 2 y está en marcha.\n\n## Cambios\n- `main.go`: ..."); got != "He subido la versión 2 y está en marcha." {
		t.Errorf("voice line: %q", got)
	}
	if got := spoken("**Hecho.** El [log](http://x) dice `OK`.\n\n```\ncode\n```"); got != "Hecho. El log dice OK." {
		t.Errorf("markdown: %q", got)
	}
	long := "Primera frase bastante larga para llenar espacio. " + string(make([]byte, 0)) + "Segunda frase que también ocupa bastante sitio en el texto. Tercera frase que ya no debería caber porque pasa del límite de trescientos caracteres que se leen en voz alta por el altavoz sin cansar a nadie que escuche."
	if got := spoken(long + " " + long); len(got) > 300 || got[len(got)-1] != '.' {
		t.Errorf("long: %d %q", len(got), got)
	}
}
