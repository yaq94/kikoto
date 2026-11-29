package httpapi

import "github.com/yexca/kikoto/backend/internal/translation"

func translationProtectedNames(names []string, texts ...string) []string {
	return translation.ProtectedNames(names, texts...)
}
