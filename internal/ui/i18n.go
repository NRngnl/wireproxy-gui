package ui

import (
	"embed"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"text/template"

	"github.com/NRngnl/wireproxy-gui/internal/application"
	"github.com/NRngnl/wireproxy-gui/internal/connection"
	"github.com/NRngnl/wireproxy-gui/internal/profile"
)

//go:embed translations/*.json
var appTranslations embed.FS

type translateFunc func(string, ...any) string

var (
	translate      translateFunc = translateEnglishCatalog
	englishCatalog map[string]string
)

func init() {
	data, err := appTranslations.ReadFile("translations/en.json")
	if err != nil {
		slog.Error("Error loading app translations", "error", err)
		return
	}
	err = json.Unmarshal(data, &englishCatalog)
	if err != nil {
		slog.Error("Error parsing app translations", "error", err)
	}
}

func tr(message string, data ...any) string {
	return translate(message, data...)
}

func translateEnglishCatalog(message string, data ...any) string {
	text := message
	if translated, ok := englishCatalog[message]; ok {
		text = translated
	}
	if len(data) == 0 {
		return text
	}
	rendered, err := renderTranslation(message, text, data[0])
	if err != nil {
		slog.Error("Error rendering app translation", "error", err)
		return text
	}
	return rendered
}

func renderTranslation(name, text string, data any) (string, error) {
	tmpl, err := template.New(name).Parse(text)
	if err != nil {
		return "", err
	}
	var out strings.Builder
	err = tmpl.Execute(&out, data)
	if err != nil {
		return "", err
	}
	return out.String(), nil
}

func localizedErrorText(err error) string {
	if err == nil {
		return ""
	}
	return localizedText(err.Error())
}

func localizedText(text string) string {
	if text == "" {
		return ""
	}
	if !strings.Contains(text, "\n") {
		return localizedTextLine(text)
	}
	var b strings.Builder
	b.Grow(len(text))
	first := true
	for line := range strings.SplitSeq(text, "\n") {
		if !first {
			b.WriteByte('\n')
		}
		first = false
		b.WriteString(localizedTextLine(line))
	}
	return b.String()
}

func localizedTextLine(text string) string {
	if localized, ok := localizedStructuredText(text); ok {
		return localized
	}
	for _, item := range localizableErrors {
		if strings.Contains(text, item.Error()) {
			text = strings.ReplaceAll(text, item.Error(), tr(item.Error()))
		}
	}
	for _, message := range localizableMessages {
		if strings.Contains(text, message) {
			text = strings.ReplaceAll(text, message, tr(message))
		}
	}
	return tr(text)
}

func localizedStructuredText(text string) (string, bool) {
	if address, ok := strings.CutPrefix(text, "connected on "); ok {
		return tr("connected on {{.Address}}", map[string]any{
			"Address": address,
		}), true
	}
	if url, ok := strings.CutPrefix(text, "Tailscale login required: open "); ok {
		return tr("Tailscale login required: open {{.URL}}", map[string]any{
			"URL": url,
		}), true
	}
	if rest, ok := strings.CutPrefix(text, "listen SOCKS5 on "); ok {
		address, message, ok := strings.Cut(rest, ": ")
		if ok {
			return tr("listen SOCKS5 on {{.Address}}: {{.Message}}", map[string]any{
				"Address": address,
				"Message": localizedTextLine(message),
			}), true
		}
	}
	for _, item := range localizedMessagePrefixes {
		if message, ok := strings.CutPrefix(text, item.prefix); ok {
			return tr(item.tmpl, map[string]any{
				"Message": localizedTextLine(message),
			}), true
		}
	}

	var address, first, second string
	n, _ := fmt.Sscanf(
		text,
		profile.ErrDuplicateBindAddress.Error()+": %s is used by %q and %q",
		&address,
		&first,
		&second,
	)
	if n == 3 {
		return tr("duplicate SOCKS5 bind address: {{.Address}} is used by \"{{.First}}\" and \"{{.Second}}\"", map[string]any{
			"Address": address,
			"First":   first,
			"Second":  second,
		}), true
	}

	var activeName string
	n, _ = fmt.Sscanf(
		text,
		profile.ErrDuplicateBindAddress.Error()+": %s is already used by active profile %q",
		&address,
		&activeName,
	)
	if n == 2 {
		return tr("duplicate SOCKS5 bind address: {{.Address}} is already used by active profile \"{{.Name}}\"", map[string]any{
			"Address": address,
			"Name":    activeName,
		}), true
	}

	return "", false
}

var localizableErrors = []error{
	application.ErrRuntimeProfileEdit,
	application.ErrRuntimeExitNodeEdit,
	application.ErrImportFileEmpty,
	application.ErrImportJSONInvalid,
	application.ErrImportProfilesEmpty,
	profile.ErrProfileNameRequired,
	profile.ErrSocksHostRequired,
	profile.ErrSocksPortNotNumber,
	profile.ErrSocksPortOutOfRange,
	profile.ErrBackendKindInvalid,
	profile.ErrWireGuardConfigMissing,
	profile.ErrWireGuardConfigEmpty,
	profile.ErrTailscaleExitNodeMode,
	profile.ErrDuplicateBindAddress,
	profile.ErrLocalForwardListenInvalid,
	profile.ErrLocalForwardTargetInvalid,
	profile.ErrLocalForwardDuplicate,
	profile.ErrLocalForwardSocksClash,
	application.ErrLocalForwardPortInUse,
	connection.ErrAlreadyConnected,
	connection.ErrExitNodesUnavailable,
	connection.ErrNotTailscale,
	connection.ErrNotRunning,
	connection.ErrInvalidProfileID,
}

var localizedMessagePrefixes = []struct {
	prefix string
	tmpl   string
}{
	{"start embedded WireGuard engine: ", "start embedded WireGuard engine: {{.Message}}"},
	{"start embedded Tailscale node: ", "start embedded Tailscale node: {{.Message}}"},
	{"configure Tailscale exit node: ", "configure Tailscale exit node: {{.Message}}"},
	{"update Tailscale exit node: ", "update Tailscale exit node: {{.Message}}"},
	{"load profiles: ", "load profiles: {{.Message}}"},
	{"save imported profiles: ", "save imported profiles: {{.Message}}"},
	{"save authenticated Tailscale profile: ", "save authenticated Tailscale profile: {{.Message}}"},
	{"restore Tailscale authentication state: ", "restore Tailscale authentication state: {{.Message}}"},
	{"import WireGuard config: ", "import WireGuard config: {{.Message}}"},
	{"wireproxy config validation failed: ", "wireproxy config validation failed: {{.Message}}"},
}

var localizableMessages = []string{
	"wireproxy config validation failed",
	"wireproxy config does not contain a SOCKS5 listener",
}
