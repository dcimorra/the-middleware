package voice

import (
	"strings"
)

// What a request asks of the house. Anything that is not one of the
// commands below is a message for the conversation being talked to: the
// commands are few and fixed so that nothing meant for an agent is taken
// for one.
type intentKind int

const (
	intentSay    intentKind = iota // a message for the current conversation
	intentNew                      // a new conversation, in a site, with a first message
	intentSwitch                   // talk to a site's conversation from now on
	intentStatus                   // how is the current one going
	intentRepeat                   // the last reply again
	intentStop                     // stop the running turn
	intentWhere                    // which conversation is this
)

type intent struct {
	kind   intentKind
	domain string // for new and switch: the site, "" for the house
	text   string // for say and new: the message
}

// Sites are the house's sites by domain, to match what was said against.
type siteMatcher struct{ domains []string }

// find the site a phrase names: its whole domain ("ejemplo punto com"),
// or its first label ("ejemplo"). The longest match wins, so "tienda
// ejemplo" is not taken for "ejemplo".
func (m siteMatcher) find(phrase string) (domain, rest string, ok bool) {
	p := " " + fold(phrase) + " "
	best, bestLen, at := "", 0, -1
	for _, d := range m.domains {
		for _, form := range forms(d) {
			if i := strings.Index(p, " "+form+" "); i >= 0 && len(form) > bestLen {
				best, bestLen, at = d, len(form), i
			}
		}
	}
	if best == "" {
		return "", phrase, false
	}
	rest = strings.TrimSpace(p[at+1+bestLen:])
	return best, rest, true
}

func forms(domain string) []string {
	f := fold(domain) // "ejemplo com"
	out := []string{f, strings.ReplaceAll(f, " ", " punto ")}
	if i := strings.Index(domain, "."); i > 0 {
		out = append(out, fold(domain[:i]))
	}
	return out
}

func hasPrefix(s string, prefixes ...string) (string, bool) {
	for _, p := range prefixes {
		if s == p {
			return "", true
		}
		if strings.HasPrefix(s, p+" ") {
			return strings.TrimSpace(s[len(p):]), true
		}
	}
	return s, false
}

// parse reads a request in Spanish.
func parse(text string, sites siteMatcher) intent {
	f := fold(text)
	switch f {
	case "para", "parar", "detente", "deten", "cancela", "cancelar", "stop":
		return intent{kind: intentStop}
	case "como va", "que tal va", "como vas", "estado", "en que estas", "como va eso", "has terminado", "ya has terminado":
		return intent{kind: intentStatus}
	case "repite", "repitelo", "leeme la ultima respuesta", "lee la ultima respuesta", "que has dicho", "ultima respuesta":
		return intent{kind: intentRepeat}
	case "donde estoy", "con quien hablo", "que conversacion es esta", "en que conversacion estoy":
		return intent{kind: intentWhere}
	}
	if rest, ok := hasPrefix(f, "nueva conversacion", "abre una conversacion", "empieza una conversacion", "crea una conversacion"); ok {
		rest, _ = hasPrefix(rest, "en", "de", "para", "sobre", "con")
		if domain, msg, ok := sites.find(rest); ok {
			msg, _ = hasPrefix(msg, "y", "que", "para")
			return intent{kind: intentNew, domain: domain, text: original(text, msg)}
		}
		if r, ok := hasPrefix(rest, "la casa", "casa", "el servidor", "general"); ok {
			r, _ = hasPrefix(r, "y", "que", "para")
			return intent{kind: intentNew, domain: "", text: original(text, r)}
		}
		return intent{kind: intentNew, domain: "", text: original(text, rest)}
	}
	if rest, ok := hasPrefix(f, "habla con", "cambia a", "pasa a", "vamos a", "ve a", "abre"); ok {
		rest, _ = hasPrefix(rest, "la conversacion de", "la conversacion", "la de", "el sitio", "la web")
		if domain, _, ok := sites.find(rest); ok {
			return intent{kind: intentSwitch, domain: domain}
		}
		if _, ok := hasPrefix(rest, "la casa", "casa", "el servidor"); ok {
			return intent{kind: intentSwitch, domain: ""}
		}
	}
	return intent{kind: intentSay, text: text}
}

// original is the part of what was said that the folded tail stands for,
// with its case and punctuation: an agent reads "Añade un botón «Comprar»"
// better than "anade un boton comprar". The folded words are found again
// in the original by counting them from its end.
func original(text, foldedTail string) string {
	if foldedTail == "" {
		return ""
	}
	n := len(strings.Fields(foldedTail))
	words := strings.Fields(text)
	// a folded word may come from a word with punctuation that folds to
	// two ("ejemplo.com"): count folded words from the end
	count := 0
	for i := len(words) - 1; i >= 0; i-- {
		count += len(strings.Fields(fold(words[i])))
		if count >= n {
			return strings.TrimLeft(strings.Join(words[i:], " "), ",:;.- ")
		}
	}
	return text
}
