package provider

import (
	"errors"
	"net/http"
	"slices"
	"strings"
)

// errUnreadableLink says that a Link header mentions a next page, but not in a form
// that can be followed.
var errUnreadableLink = errors.New("pagination: unreadable Link header")

// nextFromLinkHeader returns the target of the first link with the relation "next"
// (RFC 8288), over all Link headers, or "" when there is none.
func nextFromLinkHeader(h http.Header) (string, error) {
	var err error
	for _, header := range h.Values("Link") {
		links, complete := splitOutside(header, ',')
		for i, link := range links {
			target, params, ok := cutTarget(link)
			// only the last link can be missing its closing quote or bracket
			readable := ok && (complete || i < len(links)-1)
			if readable && hasRelation(params, "next") {
				return target, nil
			}
			if !readable && strings.Contains(strings.ToLower(link), "next") {
				err = errUnreadableLink
			}
		}
	}
	return "", err
}

// cutTarget splits `<target>; params`.
func cutTarget(link string) (target, params string, ok bool) {
	_, rest, opened := strings.Cut(link, "<")
	target, params, closed := strings.Cut(rest, ">")
	return strings.TrimSpace(target), params, opened && closed
}

// hasRelation reports whether the first rel parameter lists the relation. Names and
// relations ignore case, and one rel can hold several relations.
func hasRelation(params, relation string) bool {
	parts, _ := splitOutside(params, ';')
	for _, param := range parts {
		name, value, _ := strings.Cut(param, "=")
		if !strings.EqualFold(strings.TrimSpace(name), "rel") {
			continue
		}
		relations := strings.Fields(strings.Trim(strings.TrimSpace(value), `"'`))
		return slices.ContainsFunc(relations, func(r string) bool { return strings.EqualFold(r, relation) })
	}
	return false
}

// splitOutside splits s at every sep that is not inside <> or a quoted string. It
// reports false when s ends inside one of them.
func splitOutside(s string, sep byte) ([]string, bool) {
	var parts []string
	var until byte // what ends the quoted string or <>, 0 outside
	start := 0
	for i := 0; i < len(s); i++ {
		switch c := s[i]; {
		case until == '"' && c == '\\':
			i++ // the next character is escaped
		case until != 0:
			if c == until {
				until = 0
			}
		case c == '"':
			until = '"'
		case c == '<':
			until = '>'
		case c == sep:
			parts = append(parts, s[start:i])
			start = i + 1
		}
	}
	return append(parts, s[start:]), until == 0
}
