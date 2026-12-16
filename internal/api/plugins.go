package api

import (
	"crypto/subtle"
	"fmt"
	"net/http"
	"net/http/httputil"
	"net/url"
	"sort"
	"strings"

	"github.com/MiniMax-AI/OpenAgentCore/internal/contracts"
)

// A plugin is a separate process beside the server. The two meet in exactly two places, and
// both carry the plugin token, a secret only they share:
//
//   - a caller's /v1/plugins/<name>/... is forwarded to the plugin once the caller is
//     authenticated, with the caller's workspace in X-OAC-Group-Id;
//   - the plugin calls the ordinary /v1 API for a workspace by naming it in X-OAC-Group-Id,
//     and /v1/console/sandbox to learn whether the installation has a sandbox.
//
// So a plugin needs no key of its own per workspace, and the server knows nothing about what
// a plugin does.
const (
	pluginTokenHeader = "X-OAC-Plugin-Token"
	pluginGroupHeader = "X-OAC-Group-Id"
	pluginUserHeader  = "X-OAC-Subject-Id"
	pluginTokenType   = "plugin"
)

// pluginAuth lets a plugin in as the workspace it names; every other request goes on to the
// ordinary authentication, without the plugin headers.
func (cp *ControlPlane) pluginAuth(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		token := r.Header.Get(pluginTokenHeader)
		group := strings.TrimSpace(r.Header.Get(pluginGroupHeader))
		r.Header.Del(pluginTokenHeader)
		r.Header.Del(pluginGroupHeader)
		r.Header.Del(pluginUserHeader)
		if token == "" {
			next.ServeHTTP(w, r)
			return
		}
		if cp.PluginToken == "" || group == "" || subtle.ConstantTimeCompare([]byte(token), []byte(cp.PluginToken)) != 1 {
			writeAPIError(w, http.StatusUnauthorized, contracts.NewAPIError(contracts.ErrorTypeAuthentication, "Unauthorized"))
			return
		}
		p := &contracts.AuthPrincipal{GroupID: group, SubjectID: "plugin", TokenType: pluginTokenType, Attributes: map[string]string{}}
		next.ServeHTTP(w, r.WithContext(WithPrincipal(r.Context(), p)))
	})
}

// handlePlugins lists the plugins of this installation, or forwards the rest of the path to one.
func (cp *ControlPlane) handlePlugins(w http.ResponseWriter, r *http.Request, rest []string) {
	p, _ := PrincipalFromContext(r.Context())
	if len(rest) == 0 {
		if r.Method != http.MethodGet {
			writeAPIError(w, http.StatusMethodNotAllowed, contracts.NewAPIError(contracts.ErrorTypeInvalidRequest, "method not allowed"))
			return
		}
		names := make([]map[string]string, 0, len(cp.Plugins))
		for name := range cp.Plugins {
			names = append(names, map[string]string{"name": name})
		}
		sort.Slice(names, func(i, j int) bool { return names[i]["name"] < names[j]["name"] })
		writeJSON(w, http.StatusOK, map[string]any{"data": names})
		return
	}
	target := cp.Plugins[rest[0]]
	if target == nil || p.TokenType == pluginTokenType {
		writeAPIError(w, http.StatusNotFound, contracts.NewAPIError(contracts.ErrorTypeNotFound, fmt.Sprintf("Plugin %q is not enabled on this installation. Where the server is installed, run: oac plugin enable %s", rest[0], rest[0])))
		return
	}
	proxy := &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.SetURL(target)
			pr.Out.URL.Path = strings.TrimSuffix(target.Path, "/") + "/" + strings.Join(rest[1:], "/")
			pr.Out.URL.RawPath = ""
			// The caller's own credentials stop here.
			for _, h := range []string{"X-Api-Key", "Authorization", "Cookie", "X-Group-Id"} {
				pr.Out.Header.Del(h)
			}
			pr.Out.Header.Set(pluginTokenHeader, cp.PluginToken)
			pr.Out.Header.Set(pluginGroupHeader, p.GroupID)
			pr.Out.Header.Set(pluginUserHeader, p.SubjectID)
		},
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, _ error) {
			writeAPIError(w, http.StatusBadGateway, contracts.NewAPIError(contracts.ErrorTypeAPI, fmt.Sprintf("Plugin %q is not answering. Check that it is running.", rest[0])))
		},
	}
	proxy.ServeHTTP(w, r)
}

// ParsePlugins reads "name=http://host:port" entries.
func ParsePlugins(entries []string) (map[string]*url.URL, error) {
	out := map[string]*url.URL{}
	for _, e := range entries {
		name, raw, ok := strings.Cut(strings.TrimSpace(e), "=")
		u, err := url.Parse(raw)
		if !ok || name == "" || strings.ContainsAny(name, "/ ") || err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
			return nil, fmt.Errorf("plugin %q: want name=http://host:port", e)
		}
		out[name] = u
	}
	return out, nil
}
