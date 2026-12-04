package webfetch

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	stdhtml "html"
	"net/http"
	"net/url"
	"strings"
	"unicode"
	"unicode/utf8"
)

// extract renders a fetched response as readable content. The response
// Content-Type is advisory only: the fetch contract returns the body of the
// page that was asked for, and a JSON API, an RSS or XML feed, a source file,
// and a plain-text document are all legitimate targets. Nothing is rejected
// because of its media type, so a caller never has to guess which types the
// gateway happens to allow.
func extract(body []byte, contentType string, base *url.URL) (Page, error) {
	mediaType, params := "", map[string]string(nil)
	if declared, declaredParams, err := parseMediaType(contentType); err == nil {
		mediaType, params = declared, declaredParams
	}
	if mediaType == "" {
		// Sniff only when the origin sent no usable type, and only to keep real
		// HTML on the markup path.
		if detected, detectedParams, err := parseMediaType(http.DetectContentType(bodyPrefix(body, 512))); err == nil {
			mediaType, params = detected, detectedParams
		}
	}
	decoded := decodeCharset(body, params["charset"])
	switch {
	case isHTMLMediaType(mediaType):
		return htmlToMarkdown(decoded, base), nil
	case isJSONMediaType(mediaType):
		return Page{Title: markdownTitle(decoded), Content: normalizeJSON(decoded)}, nil
	default:
		content := normalizeMarkdown(decoded)
		return Page{Title: markdownTitle(content), Content: content}, nil
	}
}

func isHTMLMediaType(mediaType string) bool {
	return mediaType == "text/html" || mediaType == "application/xhtml+xml"
}

func isJSONMediaType(mediaType string) bool {
	return mediaType == "application/json" || mediaType == "text/json" ||
		strings.HasSuffix(mediaType, "+json")
}

func bodyPrefix(body []byte, n int) []byte {
	if len(body) > n {
		return body[:n]
	}
	return body
}

// decodeCharset converts the body to UTF-8. An unsupported or absent charset
// must not fail a fetch that already received content, so undecodable bytes are
// replaced instead of rejected.
func decodeCharset(body []byte, charset string) string {
	switch strings.ToLower(strings.TrimSpace(charset)) {
	case "", "utf-8", "utf8":
		return strings.ToValidUTF8(string(body), "�")
	default:
		return strings.ToValidUTF8(string(body), "�")
	}
}

// normalizeJSON keeps a JSON document readable in Markdown output by indenting
// it. The document is left untouched when it is not valid JSON, so a truncated
// or streaming payload still reaches the caller verbatim.
func normalizeJSON(s string) string {
	s = normalizeMarkdown(s)
	if s == "" || len(s) > 1<<20 {
		return s
	}
	var indented bytes.Buffer
	if err := json.Indent(&indented, []byte(s), "", "  "); err != nil {
		return s
	}
	if indented.Len() > maxMarkdownOutputBytes {
		return s
	}
	return strings.TrimSpace(indented.String())
}

func normalizePlainText(s string) string {
	s = strings.ReplaceAll(s, "\r\n", "\n")
	s = strings.ReplaceAll(s, "\r", "\n")
	return strings.TrimSpace(strings.ToValidUTF8(s, "�"))
}

func normalizeMarkdown(s string) string {
	s = strings.ReplaceAll(s, "\r\n", "\n")
	s = strings.ReplaceAll(s, "\r", "\n")
	return strings.TrimSpace(strings.ToValidUTF8(s, "�"))
}

func markdownTitle(content string) string {
	for _, line := range strings.Split(content, "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "#") {
			level := 0
			for level < len(line) && line[level] == '#' {
				level++
			}
			if level <= 6 && level < len(line) && line[level] == ' ' {
				return strings.TrimSpace(line[level:])
			}
		}
	}
	return ""
}

type htmlToken struct {
	text       string
	name       string
	attrs      map[string]string
	start      bool
	end        bool
	selfClosed bool
}

func htmlToMarkdown(source string, base *url.URL) Page {
	parser := &htmlMarkdown{base: base}
	for pos := 0; pos < len(source); {
		token, next := nextHTMLToken(source, pos)
		if next <= pos {
			break
		}
		pos = next
		parser.consume(token)
	}
	content := strings.TrimSpace(parser.output.String())
	content = strings.ReplaceAll(content, "\r\n", "\n")
	content = strings.ReplaceAll(content, "\r", "\n")
	title := strings.TrimSpace(parser.title.String())
	if title == "" {
		title = markdownTitle(content)
	}
	return Page{Title: strings.Join(strings.Fields(title), " "), Content: content}
}

type listFrame struct {
	ordered bool
	next    int
}

const (
	maxMarkdownOutputBytes = 4 << 20
	maxHTMLNestingDepth    = 256
	maxHTMLAttributes      = 128
	maxHTMLAttributeBytes  = 8192
	maxHTMLTitleBytes      = 8192
)

type htmlMarkdown struct {
	output           bytes.Buffer
	title            strings.Builder
	base             *url.URL
	ignoreRoot       string
	ignoreDepth      int
	titleDepth       int
	preDepth         int
	codeFence        bool
	list             []listFrame
	links            []string
	discardListDepth int
	discardLinkDepth int
	pendingSpace     bool
}

func (p *htmlMarkdown) consume(token htmlToken) {
	if token.text != "" {
		text := stdhtml.UnescapeString(token.text)
		if p.titleDepth > 0 {
			remaining := maxHTMLTitleBytes - p.title.Len()
			if remaining > 0 {
				if len(text) > remaining {
					cut := remaining
					for cut > 0 && cut < len(text) && !utf8.RuneStart(text[cut]) {
						cut--
					}
					text = text[:cut]
				}
				p.title.WriteString(text)
			}
		}
		if p.ignoreRoot != "" || p.titleDepth > 0 {
			return
		}
		p.writeText(text)
		return
	}
	name := token.name
	if name == "" {
		return
	}
	if token.end && name == "title" && p.titleDepth > 0 {
		p.titleDepth--
		return
	}
	if token.start && name == "title" {
		p.titleDepth++
		return
	}
	if p.ignoreRoot != "" {
		if token.start && name == p.ignoreRoot && !token.selfClosed {
			p.ignoreDepth++
		}
		if token.end && name == p.ignoreRoot {
			p.ignoreDepth--
			if p.ignoreDepth == 0 {
				p.ignoreRoot = ""
			}
		}
		return
	}
	if token.start && isIgnoredElement(name) && !token.selfClosed {
		p.ignoreRoot = name
		p.ignoreDepth = 1
		return
	}
	if token.start && isIgnoredElement(name) {
		return
	}
	if token.start {
		p.startElement(name, token.attrs, token.selfClosed)
	} else if token.end {
		p.endElement(name)
	}
}

func isIgnoredElement(name string) bool {
	switch name {
	case "head", "script", "style", "nav", "header", "footer", "noscript", "template", "svg", "iframe":
		return true
	default:
		return false
	}
}

func (p *htmlMarkdown) startElement(name string, attrs map[string]string, selfClosed bool) {
	if name == "pre" {
		p.blankLine()
		p.preDepth++
		p.codeFence = false
		return
	}
	if p.preDepth > 0 {
		if name == "code" && !p.codeFence {
			p.writeString("```" + codeLanguage(attrs["class"]) + "\n")
			p.codeFence = true
			return
		}
		if isVoidElement(name) || selfClosed {
			return
		}
		return
	}
	if p.discardListDepth > 0 {
		if (name == "ul" || name == "ol") && !selfClosed {
			p.discardListDepth++
		}
		return
	}
	switch {
	case isHeading(name):
		p.blankLine()
		level := int(name[1] - '0')
		p.writeString(strings.Repeat("#", level))
		p.writeByte(' ')
	case name == "p" || name == "div" || name == "article" || name == "section" || name == "main" || name == "blockquote":
		p.blankLine()
	case name == "br":
		p.newline()
	case name == "hr":
		p.blankLine()
		p.writeString("---")
		p.blankLine()
	case name == "ul" || name == "ol":
		if len(p.list) >= maxHTMLNestingDepth {
			if !selfClosed {
				p.discardListDepth = 1
			}
			return
		}
		if len(p.list) == 0 {
			p.blankLine()
		} else {
			p.newline()
		}
		frame := listFrame{ordered: name == "ol", next: 1}
		if value, ok := attrs["start"]; ok {
			if n, err := parsePositiveInt(value); err == nil {
				frame.next = n
			}
		}
		p.list = append(p.list, frame)
	case name == "li":
		p.newline()
		if len(p.list) == 0 {
			p.writeString("- ")
			break
		}
		frame := &p.list[len(p.list)-1]
		if len(p.list) > 1 {
			p.writeRepeat("  ", len(p.list)-1)
		}
		if frame.ordered {
			p.writeString(fmt.Sprintf("%d. ", frame.next))
			frame.next++
		} else {
			p.writeString("- ")
		}
	case name == "strong" || name == "b":
		p.flushPendingSpace()
		p.writeString("**")
	case name == "em" || name == "i":
		p.flushPendingSpace()
		p.writeByte('*')
	case name == "code":
		p.flushPendingSpace()
		p.writeByte('`')
	case name == "a":
		if p.discardLinkDepth > 0 {
			if !selfClosed {
				p.discardLinkDepth++
			}
			return
		}
		if len(p.links) >= maxHTMLNestingDepth {
			if !selfClosed {
				p.discardLinkDepth = 1
			}
			return
		}
		href := p.safeLink(attrs["href"])
		if !selfClosed {
			p.links = append(p.links, href)
		}
		if href != "" && !selfClosed {
			p.flushPendingSpace()
			p.writeByte('[')
		}
	}
}

func (p *htmlMarkdown) endElement(name string) {
	if name == "pre" && p.preDepth > 0 {
		p.preDepth--
		if !p.codeFence {
			p.writeString("```\n")
		}
		data := p.output.Bytes()
		if len(data) == 0 || data[len(data)-1] != '\n' {
			p.writeByte('\n')
		}
		p.writeString("```")
		p.blankLine()
		p.codeFence = false
		return
	}
	if p.preDepth > 0 {
		return
	}
	if p.discardListDepth > 0 {
		if name == "ul" || name == "ol" {
			p.discardListDepth--
		}
		return
	}
	if p.discardLinkDepth > 0 {
		if name == "a" {
			p.discardLinkDepth--
		}
		return
	}
	switch {
	case isHeading(name):
		p.blankLine()
	case name == "p" || name == "div" || name == "article" || name == "section" || name == "main" || name == "blockquote":
		p.blankLine()
	case name == "ul" || name == "ol":
		if len(p.list) > 0 {
			p.list = p.list[:len(p.list)-1]
		}
		if len(p.list) == 0 {
			p.blankLine()
		} else {
			p.newline()
		}
	case name == "strong" || name == "b":
		p.writeString("**")
	case name == "em" || name == "i":
		p.writeByte('*')
	case name == "code":
		p.writeByte('`')
	case name == "a":
		p.writeLinkClose()
	}
}

func (p *htmlMarkdown) writeText(text string) {
	if text == "" {
		return
	}
	if p.preDepth > 0 {
		p.writeString(text)
		return
	}
	for i := 0; i < len(text); {
		r, size := utf8.DecodeRuneInString(text[i:])
		if unicode.IsSpace(r) {
			p.pendingSpace = p.output.Len() > 0
			i += size
			continue
		}
		start := i
		for i < len(text) {
			r, size = utf8.DecodeRuneInString(text[i:])
			if unicode.IsSpace(r) {
				break
			}
			i += size
		}
		p.flushPendingSpace()
		p.writeString(text[start:i])
	}
}

func (p *htmlMarkdown) writeString(value string) {
	if value == "" || p.output.Len() >= maxMarkdownOutputBytes {
		return
	}
	remaining := maxMarkdownOutputBytes - p.output.Len()
	if len(value) > remaining {
		cut := remaining
		for cut > 0 && cut < len(value) && !utf8.RuneStart(value[cut]) {
			cut--
		}
		value = value[:cut]
	}
	_, _ = p.output.WriteString(value)
}

func (p *htmlMarkdown) writeRepeat(value string, count int) {
	if value == "" || count <= 0 || p.output.Len() >= maxMarkdownOutputBytes {
		return
	}
	remaining := maxMarkdownOutputBytes - p.output.Len()
	maxCount := remaining / len(value)
	if count > maxCount {
		count = maxCount
	}
	for i := 0; i < count; i++ {
		_, _ = p.output.WriteString(value)
	}
}

func (p *htmlMarkdown) writeByte(value byte) {
	if p.output.Len() < maxMarkdownOutputBytes {
		_ = p.output.WriteByte(value)
	}
}

func (p *htmlMarkdown) trimTrailingWhitespace() {
	data := p.output.Bytes()
	end := len(data)
	for end > 0 {
		switch data[end-1] {
		case ' ', '\t', '\r', '\n':
			end--
		default:
			p.output.Truncate(end)
			return
		}
	}
	p.output.Truncate(0)
}

func (p *htmlMarkdown) flushPendingSpace() {
	if !p.pendingSpace || p.output.Len() == 0 {
		p.pendingSpace = false
		return
	}
	data := p.output.Bytes()
	last := data[len(data)-1]
	if last != '\n' && last != ' ' && last != '[' {
		p.writeByte(' ')
	}
	p.pendingSpace = false
}

func (p *htmlMarkdown) blankLine() {
	p.pendingSpace = false
	if p.output.Len() >= maxMarkdownOutputBytes {
		return
	}
	p.trimTrailingWhitespace()
	if p.output.Len() > 0 {
		p.writeString("\n\n")
	}
}

func (p *htmlMarkdown) newline() {
	p.pendingSpace = false
	if p.output.Len() >= maxMarkdownOutputBytes {
		return
	}
	p.trimTrailingWhitespace()
	if p.output.Len() > 0 {
		p.writeByte('\n')
	}
}

func (p *htmlMarkdown) safeLink(raw string) string {
	raw = strings.TrimSpace(stdhtml.UnescapeString(raw))
	if raw == "" || len(raw) > maxHTMLAttributeBytes || p.base == nil {
		return ""
	}
	ref, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	resolved := p.base.ResolveReference(ref)
	if (resolved.Scheme != "http" && resolved.Scheme != "https") || resolved.Host == "" || resolved.User != nil {
		return ""
	}
	return strings.ReplaceAll(resolved.String(), ")", "%29")
}

func (p *htmlMarkdown) writeLinkClose() {
	if len(p.links) == 0 {
		return
	}
	last := len(p.links) - 1
	href := p.links[last]
	p.links = p.links[:last]
	if href != "" {
		p.writeString("](" + href + ")")
	}
}

func codeLanguage(class string) string {
	for _, field := range strings.Fields(class) {
		if strings.HasPrefix(field, "language-") && len(field) > len("language-") {
			lang := field[len("language-"):]
			if len(lang) <= 32 {
				return strings.Map(func(r rune) rune {
					if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '_' || r == '+' || r == '-' || r == '.' {
						return r
					}
					return -1
				}, lang)
			}
		}
	}
	return ""
}

func isHeading(name string) bool {
	return len(name) == 2 && name[0] == 'h' && name[1] >= '1' && name[1] <= '6'
}

func isVoidElement(name string) bool {
	switch name {
	case "area", "base", "br", "col", "embed", "hr", "img", "input", "link", "meta", "param", "source", "track", "wbr":
		return true
	default:
		return false
	}
}

func parsePositiveInt(s string) (int, error) {
	var n int
	if s == "" {
		return 0, errors.New("empty number")
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return 0, errors.New("invalid number")
		}
		n = n*10 + int(r-'0')
		if n > 1000000 {
			return 0, errors.New("number too large")
		}
	}
	if n < 1 {
		return 0, errors.New("number must be positive")
	}
	return n, nil
}

func nextHTMLToken(source string, start int) (htmlToken, int) {
	if start >= len(source) {
		return htmlToken{}, start
	}
	lt := strings.IndexByte(source[start:], '<')
	if lt < 0 {
		return htmlToken{text: source[start:]}, len(source)
	}
	lt += start
	if lt > start {
		return htmlToken{text: source[start:lt]}, lt
	}
	if strings.HasPrefix(source[lt:], "<!--") {
		if end := strings.Index(source[lt+4:], "-->"); end >= 0 {
			return htmlToken{}, lt + 4 + end + 3
		}
		return htmlToken{}, len(source)
	}
	if lt+1 >= len(source) || source[lt+1] == '!' || source[lt+1] == '?' {
		if end := strings.IndexByte(source[lt:], '>'); end >= 0 {
			return htmlToken{}, lt + end + 1
		}
		return htmlToken{}, len(source)
	}
	quote := byte(0)
	end := -1
	for i := lt + 1; i < len(source); i++ {
		ch := source[i]
		if quote != 0 {
			if ch == quote {
				quote = 0
			}
			continue
		}
		if ch == '\'' || ch == '"' {
			quote = ch
		} else if ch == '>' {
			end = i
			break
		}
	}
	if end < 0 {
		return htmlToken{text: source[lt:]}, len(source)
	}
	inside := strings.TrimSpace(source[lt+1 : end])
	if inside == "" {
		return htmlToken{text: "< >"}, end + 1
	}
	token := htmlToken{}
	if inside[0] == '/' {
		token.end = true
		inside = strings.TrimSpace(inside[1:])
	} else {
		token.start = true
	}
	if strings.HasSuffix(inside, "/") {
		token.selfClosed = true
		inside = strings.TrimSpace(strings.TrimSuffix(inside, "/"))
	}
	nameEnd := 0
	for nameEnd < len(inside) && !isHTMLSpace(inside[nameEnd]) && inside[nameEnd] != '/' {
		nameEnd++
	}
	if nameEnd == 0 {
		return htmlToken{text: source[lt : end+1]}, end + 1
	}
	token.name = strings.ToLower(inside[:nameEnd])
	if token.start {
		token.attrs = parseHTMLAttrs(inside[nameEnd:])
	}
	return token, end + 1
}

func parseHTMLAttrs(s string) map[string]string {
	attrs := make(map[string]string)
	for pos := 0; pos < len(s) && len(attrs) < maxHTMLAttributes; {
		for pos < len(s) && (isHTMLSpace(s[pos]) || s[pos] == '/') {
			pos++
		}
		if pos >= len(s) {
			break
		}
		start := pos
		for pos < len(s) && !isHTMLSpace(s[pos]) && s[pos] != '=' && s[pos] != '/' {
			pos++
		}
		if start == pos {
			pos++
			continue
		}
		key := strings.ToLower(s[start:pos])
		for pos < len(s) && isHTMLSpace(s[pos]) {
			pos++
		}
		value := ""
		if pos < len(s) && s[pos] == '=' {
			pos++
			for pos < len(s) && isHTMLSpace(s[pos]) {
				pos++
			}
			if pos < len(s) && (s[pos] == '\'' || s[pos] == '"') {
				quote := s[pos]
				pos++
				start = pos
				for pos < len(s) && s[pos] != quote {
					pos++
				}
				value = s[start:pos]
				if pos < len(s) {
					pos++
				}
			} else {
				start = pos
				for pos < len(s) && !isHTMLSpace(s[pos]) {
					pos++
				}
				value = s[start:pos]
			}
		}
		if len(value) > maxHTMLAttributeBytes {
			value = value[:maxHTMLAttributeBytes]
		}
		if _, exists := attrs[key]; !exists {
			attrs[key] = stdhtml.UnescapeString(value)
		}
	}
	return attrs
}

func isHTMLSpace(b byte) bool {
	return b == ' ' || b == '\t' || b == '\n' || b == '\r' || b == '\f'
}
