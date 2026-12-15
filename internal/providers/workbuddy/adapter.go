// Package workbuddy adapts the existing request preparer without changing its
// normalization, legacy prompt behavior, or session identity encoding.
package workbuddy

import "workbuddy2api/internal/upstream"

type Adapter struct{ Client *upstream.Client }

func (a Adapter) Prepare(doc map[string]any, rewrite func(map[string]any) error) ([]byte, error) {
	return a.Client.PrepareChatBodyWithRewrite(doc, rewrite)
}
