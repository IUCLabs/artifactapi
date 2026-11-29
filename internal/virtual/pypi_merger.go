package virtual

import (
	"bytes"
	"encoding/json"
	"fmt"
	"html"
	"net/url"
	"regexp"
	"sort"
	"strings"

	"github.com/IUCLabs/artifactapi/internal/provider/pypi"
	"github.com/IUCLabs/artifactapi/pkg/models"
)

func init() {
	RegisterMerger(models.PackagePyPI, &PyPIMerger{})
}

type PyPIMerger struct{}

var (
	pypiAnchorRe    = regexp.MustCompile(`(?is)<a\s([^>]*)>(.*?)</a>`)
	pypiHrefRe      = regexp.MustCompile(`(?is)\bhref\s*=\s*(?:"([^"]*)"|'([^']*)')`)
	pypiNormalizeRe = regexp.MustCompile(`[-_.]+`)
)

// pypiLink is one simple-index anchor: its decoded href, its other attributes
// verbatim and its (still HTML-escaped) text.
type pypiLink struct {
	href, attrs, text string
}

// MergeIndexes merges simple (PEP 503 HTML or PEP 691 JSON) member pages into
// one HTML page. Project links stay relative so the client keeps resolving
// projects through the virtual; file links point at the owning member's route.
func (m *PyPIMerger) MergeIndexes(members []MemberIndex, proxyBaseURL string) ([]byte, error) {
	links := map[string]pypiLink{}
	rewriter := &pypi.Provider{}

	for _, member := range members {
		body := member.Body
		if member.RepoType != models.RepoTypeLocal && proxyBaseURL != "" {
			body = rewriter.RewriteServed(body, models.Remote{Name: member.RemoteName, BaseURL: member.BaseURL}, proxyBaseURL)
		}
		for _, l := range parsePyPILinks(body) {
			if l.text == "" {
				continue
			}
			if _, exists := links[l.text]; exists {
				continue
			}
			l.href = pypiMemberHref(member, l, proxyBaseURL)
			links[l.text] = l
		}
	}

	keys := make([]string, 0, len(links))
	for k := range links {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	var sb strings.Builder
	sb.WriteString("<!DOCTYPE html>\n<html><body>\n")
	for _, k := range keys {
		l := links[k]
		fmt.Fprintf(&sb, "  <a href=\"%s\"%s>%s</a>\n", html.EscapeString(l.href), l.attrs, l.text)
	}
	sb.WriteString("</body></html>\n")

	return []byte(sb.String()), nil
}

func pypiMemberHref(member MemberIndex, l pypiLink, proxyBaseURL string) string {
	if l.href == "" {
		return ""
	}
	pathPart, _, _ := strings.Cut(l.href, "#")
	if strings.HasSuffix(pathPart, "/") {
		return strings.ToLower(pypiNormalizeRe.ReplaceAllString(html.UnescapeString(l.text), "-")) + "/"
	}
	if proxyBaseURL == "" {
		return l.href
	}
	if u, err := url.Parse(l.href); err == nil && u.IsAbs() {
		return l.href
	}
	routePrefix := string(models.RepoTypeRemote)
	if member.RepoType == models.RepoTypeLocal {
		routePrefix = string(models.RepoTypeLocal)
	}
	return fmt.Sprintf("%s/api/v1/%s/%s/%s",
		strings.TrimRight(proxyBaseURL, "/"),
		routePrefix,
		url.PathEscape(member.RemoteName),
		strings.TrimLeft(l.href, "/"))
}

func parsePyPILinks(body []byte) []pypiLink {
	if trimmed := bytes.TrimSpace(body); len(trimmed) > 0 && trimmed[0] == '{' {
		return parsePyPIJSON(trimmed)
	}
	var out []pypiLink
	for _, m := range pypiAnchorRe.FindAllStringSubmatch(string(body), -1) {
		attrs := m[1]
		var href string
		if loc := pypiHrefRe.FindStringSubmatchIndex(attrs); loc != nil {
			if loc[2] >= 0 {
				href = attrs[loc[2]:loc[3]]
			} else {
				href = attrs[loc[4]:loc[5]]
			}
			attrs = attrs[:loc[0]] + attrs[loc[1]:]
		}
		attrs = strings.TrimSpace(attrs)
		if attrs != "" {
			attrs = " " + attrs
		}
		out = append(out, pypiLink{
			href:  html.UnescapeString(href),
			attrs: attrs,
			text:  strings.TrimSpace(m[2]),
		})
	}
	return out
}

type pypiJSONPage struct {
	Projects []struct {
		Name string `json:"name"`
	} `json:"projects"`
	Files []struct {
		Filename             string            `json:"filename"`
		URL                  string            `json:"url"`
		Hashes               map[string]string `json:"hashes"`
		RequiresPython       *string           `json:"requires-python"`
		CoreMetadata         json.RawMessage   `json:"core-metadata"`
		DistInfoMetadata     json.RawMessage   `json:"dist-info-metadata"`
		DataDistInfoMetadata json.RawMessage   `json:"data-dist-info-metadata"`
		Yanked               json.RawMessage   `json:"yanked"`
	} `json:"files"`
}

// parsePyPIJSON converts a PEP 691 page into the anchors its PEP 503 form has.
func parsePyPIJSON(body []byte) []pypiLink {
	var page pypiJSONPage
	if err := json.Unmarshal(body, &page); err != nil {
		return nil
	}
	var out []pypiLink
	for _, p := range page.Projects {
		out = append(out, pypiLink{href: p.Name + "/", text: html.EscapeString(p.Name)})
	}
	for _, f := range page.Files {
		href := f.URL
		if !strings.Contains(href, "#") {
			if h, ok := f.Hashes["sha256"]; ok {
				href += "#sha256=" + h
			}
		}
		var attrs strings.Builder
		if f.RequiresPython != nil && *f.RequiresPython != "" {
			fmt.Fprintf(&attrs, ` data-requires-python="%s"`, html.EscapeString(*f.RequiresPython))
		}
		meta := f.CoreMetadata
		if len(meta) == 0 {
			meta = f.DistInfoMetadata
		}
		if len(meta) == 0 {
			meta = f.DataDistInfoMetadata
		}
		if v, ok := pypiMetadataAttr(meta); ok {
			fmt.Fprintf(&attrs, ` data-dist-info-metadata="%s" data-core-metadata="%s"`, v, v)
		}
		if v, ok := pypiYankedAttr(f.Yanked); ok {
			fmt.Fprintf(&attrs, ` data-yanked="%s"`, html.EscapeString(v))
		}
		out = append(out, pypiLink{href: href, attrs: attrs.String(), text: html.EscapeString(f.Filename)})
	}
	return out
}

func pypiMetadataAttr(raw json.RawMessage) (string, bool) {
	var b bool
	if json.Unmarshal(raw, &b) == nil {
		return "true", b
	}
	var hashes map[string]string
	if json.Unmarshal(raw, &hashes) != nil {
		return "", false
	}
	if h, ok := hashes["sha256"]; ok {
		return "sha256=" + html.EscapeString(h), true
	}
	return "true", true
}

func pypiYankedAttr(raw json.RawMessage) (string, bool) {
	var b bool
	if json.Unmarshal(raw, &b) == nil {
		return "", b
	}
	var reason string
	if json.Unmarshal(raw, &reason) == nil {
		return reason, true
	}
	return "", false
}
