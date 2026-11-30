package bohrium

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

func sciXSearchSources(service string, payload map[string]any, req SciXSearchRequest) ([]SciXSearchSource, error) {
	invalid := func() ([]SciXSearchSource, error) {
		return nil, &SciXSearchError{StatusCode: http.StatusBadGateway, Code: "search_invalid_response", Message: "search returned an invalid result list"}
	}
	var raw any
	switch service {
	case "glm":
		raw = payload["search_result"]
	case "serper":
		raw = payload["organic"]
	case "exa":
		raw = payload["results"]
	case "bohrium":
		code := fmt.Sprint(payload["code"])
		if code != "0" && code != "200" {
			return invalid()
		}
		raw = payload["data"]
	default:
		return invalid()
	}
	items, ok := raw.([]any)
	if !ok {
		return invalid()
	}
	sources := make([]SciXSearchSource, 0, len(items))
	seen := make(map[string]bool)
	usable := 0
	for _, item := range items {
		m, ok := item.(map[string]any)
		if !ok {
			continue
		}
		source := sciXSearchSource(service, m, req.Location)
		if source.URL == "" {
			continue
		}
		usable++
		if req.Site != "" {
			u, _ := url.Parse(source.URL)
			host := strings.ToLower(u.Hostname())
			if host != req.Site && !strings.HasSuffix(host, "."+req.Site) {
				continue
			}
		}
		key := source.URL
		if source.Paper != nil {
			key = "paper:" + source.Paper.JournalLanguage + ":" + source.Paper.PaperID
		} else if source.DOI != "" {
			key = "doi:" + strings.ToLower(source.DOI)
		}
		if seen[key] {
			continue
		}
		seen[key] = true
		sources = append(sources, source)
		if len(sources) == req.Limit {
			break
		}
	}
	if len(items) > 0 && usable == 0 {
		return invalid()
	}
	return sources, nil
}

func sciXSearchSource(service string, m map[string]any, language string) SciXSearchSource {
	text := func(keys ...string) string { return searchFirstText(m, keys...) }
	s := SciXSearchSource{URL: searchSafeURL(text("url")), Title: text("title")}
	switch service {
	case "glm", "serper":
		s.URL = searchSafeURL(text("link"))
		if service == "glm" {
			s.Favicon = searchSafeURL(text("icon"))
			s.Excerpt, s.PublicationDate = text("content"), text("publish_date")
		} else {
			s.Excerpt = text("snippet")
			for _, layout := range []string{"2006-01-02", "Jan 2, 2006"} {
				if date, err := time.Parse(layout, text("date")); err == nil {
					s.PublicationDate = date.Format("2006-01-02")
					break
				}
			}
		}
	case "bohrium":
		zh := language == "zh"
		lang, titleKeys, journalKeys, abstractKeys := "english", []string{"enName", "zhName"}, []string{"publicationEnName", "publicationZhName"}, []string{"enAbstract", "zhAbstract"}
		if zh {
			lang, titleKeys, journalKeys, abstractKeys = "chinese", []string{"zhName", "enName"}, []string{"publicationZhName", "publicationEnName"}, []string{"zhAbstract", "enAbstract"}
		}
		s.Title = searchFirstText(m, titleKeys...)
		s.Journal = searchFirstText(m, journalKeys...)
		s.Abstract = searchFirstText(m, abstractKeys...)
		s.DOI, s.PublicationDate = text("doi"), text("coverDateStart")
		s.URL = searchSafeURL(text("paperUrl"))
		if s.URL == "" {
			s.URL = searchSafeURL(text("url"))
		}
		if id := text("paperId", "articleId"); id != "" {
			s.Paper = &SciXSearchPaper{PaperID: id, JournalLanguage: lang, SEOTitle: text("seoTitle")}
			publicationNumber, parseErr := strconv.ParseFloat(fmt.Sprint(m["publicationId"]), 64)
			publicationID := int64(publicationNumber)
			if parseErr == nil && publicationNumber == float64(publicationID) && publicationID > 0 && publicationID <= 9007199254740991 {
				s.Paper.PublicationID = publicationID
				if s.URL == "" {
					title := searchFirstText(m, "seoTitle")
					if title == "" {
						title = s.Title
					}
					if title == "" {
						title = "paper"
					}
					s.URL = "https://www.bohrium.com/paper-details/" + url.PathEscape(strings.ToLower(title)) + "/" + url.PathEscape(id) + "-" + strconv.FormatInt(publicationID, 10)
					if zh {
						s.URL += "?langType=zh"
					}
				}
			}
		}
		if s.Abstract == "" {
			pieces := text("pieces")
			var list []string
			if json.Unmarshal([]byte(pieces), &list) == nil {
				s.Excerpt = strings.Join(list, "\n\n")
			} else {
				s.Excerpt = pieces
			}
		}
		s.Authors = searchAuthors(m["authors"])
	case "exa":
		var properties map[string]any
		entities, _ := m["entities"].([]any)
		for _, raw := range entities {
			entity, _ := raw.(map[string]any)
			if entity["type"] == "publication" {
				properties, _ = entity["properties"].(map[string]any)
				break
			}
		}
		s.Title = searchFirstText(m, "title")
		if s.Title == "" {
			s.Title = searchFirstText(properties, "title")
		}
		s.PublicationDate = searchFirstText(properties, "date")
		if s.PublicationDate == "" {
			s.PublicationDate = text("publishedDate")
		}
		if s.PublicationDate == "" {
			if year, ok := properties["year"].(float64); ok {
				s.PublicationDate = strconv.FormatFloat(year, 'f', -1, 64)
			}
		}
		s.Journal = searchFirstText(properties, "journal", "venue")
		if s.Journal == "" {
			s.Journal = text("journal")
		}
		s.DOI, s.Abstract = text("doi"), searchFirstText(properties, "abstract")
		if s.DOI == "" {
			s.DOI = searchFirstText(properties, "doi")
		}
		if s.Abstract == "" {
			s.Abstract = text("abstract")
		}
		s.Authors = searchAuthors(properties["authors"])
		if len(s.Authors) == 0 {
			s.Authors = searchAuthors(m["authors"])
		}
		if len(s.Authors) == 0 {
			s.Authors = searchAuthors(m["author"])
		}
		if s.Abstract == "" {
			highlights, _ := m["highlights"].([]any)
			parts := make([]string, 0, len(highlights))
			for _, highlight := range highlights {
				if value, ok := highlight.(string); ok && strings.TrimSpace(value) != "" {
					parts = append(parts, strings.TrimSpace(value))
				}
			}
			s.Excerpt = strings.Join(parts, "\n\n")
		}
	}
	return s
}

func searchFirstText(m map[string]any, keys ...string) string {
	for _, key := range keys {
		if value, ok := m[key].(string); ok && strings.TrimSpace(value) != "" {
			return strings.TrimSpace(value)
		}
	}
	return ""
}

func searchSafeURL(raw string) string {
	u, err := url.Parse(raw)
	if err == nil && (u.Scheme == "http" || u.Scheme == "https") && u.Hostname() != "" && u.User == nil {
		return raw
	}
	return ""
}

func searchAuthors(value any) []string {
	items, ok := value.([]any)
	if !ok {
		items = []any{value}
	}
	out := make([]string, 0)
	seen := make(map[string]bool)
	for _, item := range items {
		name, ok := item.(string)
		if !ok {
			if m, ok := item.(map[string]any); ok {
				name = searchFirstText(m, "name")
			}
		}
		name = strings.TrimSpace(name)
		if name != "" && !seen[name] {
			seen[name] = true
			out = append(out, name)
		}
	}
	return out
}

func appendSearchCallIDs(ids []string, additions ...string) []string {
	for _, addition := range additions {
		addition = strings.TrimSpace(addition)
		if addition == "" {
			continue
		}
		found := false
		for _, id := range ids {
			if id == addition {
				found = true
				break
			}
		}
		if !found {
			ids = append(ids, addition)
		}
	}
	return ids
}
