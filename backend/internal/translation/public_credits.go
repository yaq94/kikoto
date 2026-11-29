package translation

import (
	"regexp"
	"slices"
	"strings"
)

var publicCreditPatterns = []*regexp.Regexp{
	regexp.MustCompile(`(?im)(?:^|[\s　【「『〔［\[(（;；|｜])(?:CV|ＣＶ|声優|聲優|声优|配音|キャスト|サークル|社团|社團|Circle|ブランド)[\t 　]*[:：][\t 　]*[【「『〔［\[(（]?([^\r\n【】「」『』〔〕［］\[\]()（）;；|｜]+)`),
	regexp.MustCompile(`(?i)[(（][\t 　]*(?:CV|ＣＶ)[\t 　]*([^:：\r\n【】「」『』〔〕［］\[\]()（）;；|｜]+)[)）]`),
}

// ProtectedNames is the common local name set used by public field readers,
// mutation invalidation and in-flight validation. Unlabelled prose is not a
// credit. The returned set is independent of input order and duplicates.
func ProtectedNames(names []string, texts ...string) []string {
	result := slices.Clone(names)
	for _, text := range texts {
		result = append(result, NamesFromLabels(text, publicCreditPatterns)...)
	}
	for index := range result {
		result[index] = strings.TrimSpace(result[index])
	}
	slices.Sort(result)
	result = slices.Compact(result)
	return slices.DeleteFunc(result, func(name string) bool { return name == "" })
}

// NamesFromLabels shares release-credit cleanup with the sidecar reader. The
// caller supplies the labels its public text format explicitly declares.
// Distinct spellings are retained for exact-text name protection.
func NamesFromLabels(body string, patterns []*regexp.Regexp) []string {
	seen := map[string]bool{}
	var names []string
	for _, pattern := range patterns {
		for _, match := range pattern.FindAllStringSubmatch(body, -1) {
			if len(match) < 2 {
				continue
			}
			for _, name := range splitCreditNames(match[1]) {
				if !seen[name] {
					seen[name] = true
					names = append(names, name)
				}
			}
		}
	}
	slices.Sort(names)
	return names
}

func splitCreditNames(raw string) []string {
	raw = strings.TrimRight(strings.TrimSpace(raw), "。.,，;；、 ")
	fields := strings.FieldsFunc(raw, func(r rune) bool {
		return strings.ContainsRune("/／、,，&＆+", r)
	})
	var names []string
	for _, field := range fields {
		field = NormalizeCreditName(field)
		if field == "" || len([]rune(field)) > 60 || strings.Contains(field, "http") || strings.ContainsAny(field, "：:") {
			continue
		}
		names = append(names, field)
	}
	return names
}

// NormalizeCreditName removes only the wrapper or trailing annotation of a
// labelled name. Punctuation in the middle of a published name is retained.
func NormalizeCreditName(value string) string {
	value = strings.TrimSpace(strings.Trim(value, "　*・-—:："))
	if index := strings.Index(strings.ToLower(value), "http"); index > 0 {
		value = strings.TrimSpace(value[:index])
	}
	pairs := map[rune]rune{'）': '（', ')': '(', '】': '【', '」': '「', '』': '『', '〕': '〔', '］': '［'}
	for {
		runes := []rune(value)
		if len(runes) == 0 {
			return ""
		}
		last := runes[len(runes)-1]
		opener, paired := pairs[last]
		if !paired {
			return strings.TrimSpace(value)
		}
		depth, matched := 0, -1
		for index := len(runes) - 1; index >= 0; index-- {
			switch runes[index] {
			case last:
				depth++
			case opener:
				depth--
				if depth == 0 {
					matched = index
				}
			}
			if matched >= 0 {
				break
			}
		}
		if matched < 0 {
			value = strings.TrimSpace(string(runes[:len(runes)-1]))
			continue
		}
		if matched > 0 {
			return strings.TrimSpace(string(runes[:matched]))
		}
		value = strings.TrimSpace(string(runes[1 : len(runes)-1]))
	}
}
