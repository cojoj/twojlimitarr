package xt7

import (
	"math"
	"strconv"
	"strings"

	"fetchbay/internal/connector"
	"golang.org/x/net/html"
)

func attr(n *html.Node, key string) string {
	for _, a := range n.Attr {
		if a.Key == key {
			return a.Val
		}
	}
	return ""
}

func text(n *html.Node) string {
	var b strings.Builder
	for el := range n.Descendants() {
		if el.Type == html.TextNode {
			b.WriteString(el.Data)
		}
	}
	return strings.Join(strings.Fields(b.String()), " ")
}

func loggedIn(doc *html.Node) bool {
	for n := range doc.Descendants() {
		if n.Data == "a" && strings.Trim(attr(n, "href"), "/") == "wyloguj" {
			return true
		}
	}
	return false
}

func loginForm(doc *html.Node) bool {
	for n := range doc.Descendants() {
		if n.Data == "input" && attr(n, "type") == "password" && attr(n, "name") == "password" {
			return true
		}
	}
	return false
}

func searchForm(doc *html.Node) bool {
	for n := range doc.Descendants() {
		if n.Data == "form" && strings.Trim(attr(n, "action"), "/") == "mojekonto/szukaj" {
			for input := range n.Descendants() {
				if input.Data == "input" && attr(input, "name") == "search" {
					return true
				}
			}
		}
	}
	return false
}

func challenge(doc *html.Node) bool {
	for n := range doc.Descendants() {
		// A submit button and the privacy notice also mention reCAPTCHA.
		// Stop for an interactive widget or an explicit verification error.
		if n.Type == html.TextNode && n.Parent != nil && n.Parent.Data != "script" {
			msg := strings.ToLower(n.Data)
			if strings.Contains(msg, "captcha") && (strings.Contains(msg, "weryfik") || strings.Contains(msg, "nieprawid") || strings.Contains(msg, "potwierdź")) {
				return true
			}
		}
		if n.Type != html.ElementNode || n.Data == "button" {
			continue
		}
		for _, value := range []string{attr(n, "class"), attr(n, "id"), attr(n, "name")} {
			if strings.Contains(strings.ToLower(value), "captcha") || value == "cf-challenge-running" || value == "cf-turnstile" {
				return true
			}
		}
	}
	return false
}

func size(s string) int64 {
	v := strings.Fields(strings.ReplaceAll(s, ",", "."))
	if len(v) != 2 {
		return 0
	}
	x, err := strconv.ParseFloat(v[0], 64)
	if err != nil || !(x > 0) {
		return 0
	}
	unit := map[string]float64{"B": 1, "KB": 1 << 10, "MB": 1 << 20, "GB": 1 << 30, "TB": 1 << 40}[strings.ToUpper(v[1])]
	if unit == 0 || x*unit >= math.MaxInt64 {
		return 0
	}
	return int64(math.Round(x * unit))
}

func parseResults(doc *html.Node) ([]connector.Hit, error) {
	var hits []connector.Hit
	empty := false
	for n := range doc.Descendants() {
		if n.Type != html.ElementNode {
			continue
		}
		if n.Data == "div" && n.FirstChild != nil && n.FirstChild.Type == html.TextNode && strings.HasPrefix(strings.TrimSpace(n.FirstChild.Data), "Brak wyników dla ") {
			empty = true
		}
		if n.Data != "table" || attr(n, "class") != "list" {
			continue
		}
		for tr := range n.Descendants() {
			if tr.Data != "tr" {
				continue
			}
			var cells []*html.Node
			for td := range tr.ChildNodes() {
				if td.Data == "td" {
					cells = append(cells, td)
				}
			}
			if len(cells) < 4 {
				continue
			}
			for label := range cells[2].Descendants() {
				if label.Data != "label" || attr(label, "class") != "cell" {
					continue
				}
				name, host, bytes := text(label), text(cells[1]), size(text(cells[3]))
				if name == "" || len(name) > 1024 || host == "" || len(host) > 100 || bytes <= 0 {
					continue
				}
				hits = append(hits, connector.Hit{Name: name, Host: host, Bytes: bytes, Approximate: true})
				if len(hits) == 100 {
					return hits, nil
				}
				break
			}
		}
	}
	if len(hits) == 0 && !empty {
		return nil, connector.ErrPage
	}
	return hits, nil
}
