package reqproxy

import (
	"context"
	"errors"
	"net"
	"regexp"
)

var diagnosticURL = regexp.MustCompile(`(?i)[a-z][a-z0-9+.-]*://[^\s<>"']+`)
var diagnosticLegacyNode = regexp.MustCompile(`无法解析\s+"[^"\r\n]*"`)

// RedactDiagnostic is a last boundary for legacy stored diagnostics and events.
// Full URLs are deliberately omitted: credentials can also live in opaque paths,
// encoded share links, userinfo, or nonstandard query parameter names.
func RedactDiagnostic(text string) string {
	text = diagnosticURL.ReplaceAllString(text, "[已隐藏地址]")
	return diagnosticLegacyNode.ReplaceAllString(text, "无法解析 [已隐藏节点]")
}

// requestFailure never forwards url.Error, transport diagnostics, or a response
// body. Redirect/transport errors may embed the full subscription URL repeatedly.
func requestFailure(err error) string {
	switch {
	case errors.Is(err, context.Canceled):
		return "请求已取消"
	case errors.Is(err, context.DeadlineExceeded):
		return "请求超时"
	}
	var network net.Error
	if errors.As(err, &network) {
		if network.Timeout() {
			return "请求超时"
		}
		return "网络请求失败"
	}
	return "请求失败"
}
