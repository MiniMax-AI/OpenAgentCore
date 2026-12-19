package store

import (
	"bytes"
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/MiniMax-AI/OpenAgentCore/internal/contracts"
)

const (
	agentToolsetType    = "agent_toolset_20260401"
	maxAgentKeyLen      = 191
	maxPredefinedAgents = 20
	maxWebToolDomains   = 64
	maxURLSourceTools   = 128
)

var (
	httpURLRegexp           = regexp.MustCompile(`^https?://\S+$`)
	domainHostLabelRegexp   = regexp.MustCompile(`^[a-zA-Z0-9](?:[a-zA-Z0-9-]{0,61}[a-zA-Z0-9])?$`)
	isoCountryRegexp        = regexp.MustCompile(`^[A-Z]{2}$`)
	webToolOnlyFields       = []string{"allowed_domains", "blocked_domains", "user_location", "max_content_tokens", "url_sources"}
	urlSourcesAllowedKeys   = map[string]bool{
		"user_input":          true,
		"client_tool_results": true,
		"custom_tool_results": true,
		"server_tool_results": true,
		"mcp_tool_results":    true,
		"tool_results":        true,
	}
	userLocationAllowedKeys = map[string]bool{"type": true, "city": true, "country": true, "region": true, "timezone": true}
	serverToolNames         = map[string]bool{"web_search": true, "web_fetch": true}
)

// OrderedObject preserves top-level JSON object key order and raw byte payloads for unchanged fields.
type OrderedObject struct {
	Keys   []string
	Fields map[string]json.RawMessage
}

func ParseOrderedObject(raw []byte) (*OrderedObject, error) {
	dec := json.NewDecoder(bytes.NewReader(bytes.TrimSpace(raw)))
	dec.UseNumber()
	tok, err := dec.Token()
	if err != nil {
		return nil, err
	}
	delim, ok := tok.(json.Delim)
	if !ok || delim != '{' {
		return nil, fmt.Errorf("expected JSON object")
	}
	obj := &OrderedObject{Fields: make(map[string]json.RawMessage)}
	for dec.More() {
		ktok, err := dec.Token()
		if err != nil {
			return nil, err
		}
		k, ok := ktok.(string)
		if !ok {
			return nil, fmt.Errorf("expected string key")
		}
		var v json.RawMessage
		if err := dec.Decode(&v); err != nil {
			return nil, err
		}
		if _, exists := obj.Fields[k]; !exists {
			obj.Keys = append(obj.Keys, k)
		}
		obj.Fields[k] = bytes.Clone(v)
	}
	if _, err := dec.Token(); err != nil {
		return nil, err
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, fmt.Errorf("unexpected trailing JSON token")
	}
	return obj, nil
}

func (o *OrderedObject) Set(key string, val json.RawMessage) {
	if _, exists := o.Fields[key]; !exists {
		o.Keys = append(o.Keys, key)
	}
	o.Fields[key] = val
}

// Delete removes a key, and reports whether it was there.
func (o *OrderedObject) Delete(key string) bool {
	if _, exists := o.Fields[key]; !exists {
		return false
	}
	delete(o.Fields, key)
	o.Keys = slices.DeleteFunc(o.Keys, func(k string) bool { return k == key })
	return true
}

func (o *OrderedObject) MarshalRaw() (contracts.RawJSON, error) {
	var buf bytes.Buffer
	buf.WriteByte('{')
	for i, k := range o.Keys {
		if i > 0 {
			buf.WriteByte(',')
		}
		kb, err := json.Marshal(k)
		if err != nil {
			return nil, err
		}
		buf.Write(kb)
		buf.WriteByte(':')
		val := bytes.TrimSpace(o.Fields[k])
		if len(val) == 0 {
			val = []byte("null")
		}
		buf.Write(val)
	}
	buf.WriteByte('}')
	return contracts.RawJSON(buf.Bytes()), nil
}

// CanonicalJSON returns a compact deterministic JSON encoding with object keys sorted recursively.
func CanonicalJSON(raw []byte) (string, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return "", err
	}
	var buf bytes.Buffer
	if err := writeCanonicalJSON(&buf, v); err != nil {
		return "", err
	}
	return buf.String(), nil
}

func writeCanonicalJSON(buf *bytes.Buffer, v any) error {
	switch x := v.(type) {
	case nil:
		buf.WriteString("null")
	case bool:
		if x {
			buf.WriteString("true")
		} else {
			buf.WriteString("false")
		}
	case json.Number:
		buf.WriteString(x.String())
	case string:
		b, err := json.Marshal(x)
		if err != nil {
			return err
		}
		buf.Write(b)
	case []any:
		buf.WriteByte('[')
		for i, elem := range x {
			if i > 0 {
				buf.WriteByte(',')
			}
			if err := writeCanonicalJSON(buf, elem); err != nil {
				return err
			}
		}
		buf.WriteByte(']')
	case map[string]any:
		keys := make([]string, 0, len(x))
		for k := range x {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		buf.WriteByte('{')
		for i, k := range keys {
			if i > 0 {
				buf.WriteByte(',')
			}
			kb, err := json.Marshal(k)
			if err != nil {
				return err
			}
			buf.Write(kb)
			buf.WriteByte(':')
			if err := writeCanonicalJSON(buf, x[k]); err != nil {
				return err
			}
		}
		buf.WriteByte('}')
	default:
		b, err := json.Marshal(x)
		if err != nil {
			return err
		}
		buf.Write(b)
	}
	return nil
}

func invalidAgent(msg string) error {
	return &InvalidAgentError{Message: fmt.Sprintf("Invalid agent configuration: %s.", msg)}
}

func decodeJSONWithNumbers(raw []byte) (any, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, err
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, fmt.Errorf("trailing tokens")
	}
	return v, nil
}

func safePositiveInt(v any) (int64, bool) {
	num, ok := v.(json.Number)
	if !ok {
		return 0, false
	}
	s := num.String()
	if strings.ContainsAny(s, ".eE") {
		f, err := num.Float64()
		if err != nil || f < 1 || f != float64(int64(f)) {
			return 0, false
		}
		return int64(f), true
	}
	i, err := num.Int64()
	if err != nil || i < 1 {
		return 0, false
	}
	return i, true
}

func requireObject(v any, at string) (map[string]any, error) {
	m, ok := v.(map[string]any)
	if !ok || m == nil {
		return nil, invalidAgent(at + " must be an object")
	}
	return m, nil
}

func requireList(v any, exists bool, at string) ([]any, error) {
	if !exists {
		return nil, nil
	}
	arr, ok := v.([]any)
	if !ok {
		return nil, invalidAgent(at + " must be an array")
	}
	return arr, nil
}

func requireText(v any, at string) (string, error) {
	s, ok := v.(string)
	if !ok || s == "" {
		return "", invalidAgent(at + " must be a non-empty string")
	}
	return s, nil
}

func requireKey(v any, at string) (string, error) {
	s, err := requireText(v, at)
	if err != nil {
		return "", err
	}
	if len(s) > maxAgentKeyLen {
		return "", invalidAgent(fmt.Sprintf("%s must be at most %d characters", at, maxAgentKeyLen))
	}
	return s, nil
}

func requireUnique(names []string, at string) error {
	seen := make(map[string]bool, len(names))
	for _, n := range names {
		if seen[n] {
			return invalidAgent(fmt.Sprintf("%s lists %s more than once", at, n))
		}
		seen[n] = true
	}
	return nil
}

type pendingCustomRef struct {
	at    string
	names []string
}

type ParsedAgentSummary struct {
	ID             string
	Version        int64
	Name           string
	HarnessID      string
	HarnessVersion string
	HasMultiagent  bool
}

// ValidateAgentSnapshot validates raw JSON against CMA / MA AgentSnapshot rules (port/agent.js).
func ValidateAgentSnapshot(raw contracts.RawJSON) (ParsedAgentSummary, error) {
	var summary ParsedAgentSummary
	val, err := decodeJSONWithNumbers(raw)
	if err != nil {
		return summary, invalidAgent("agent must be an object")
	}
	agent, err := requireObject(val, "agent")
	if err != nil {
		return summary, err
	}
	if summary.ID, err = requireKey(agent["id"], "id"); err != nil {
		return summary, err
	}
	ver, ok := safePositiveInt(agent["version"])
	if !ok {
		return summary, invalidAgent("version must be a positive integer")
	}
	summary.Version = ver
	if summary.Name, err = requireText(agent["name"], "name"); err != nil {
		return summary, err
	}

	model, err := requireObject(agent["model"], "model")
	if err != nil {
		return summary, err
	}
	if _, err := requireText(model["id"], "model.id"); err != nil {
		return summary, err
	}
	if spd, ok := model["speed"]; ok {
		if _, err := requireText(spd, "model.speed"); err != nil {
			return summary, err
		}
	}
	if eff, ok := model["effort"]; ok {
		effObj, err := requireObject(eff, "model.effort")
		if err != nil {
			return summary, err
		}
		if _, err := requireText(effObj["type"], "model.effort.type"); err != nil {
			return summary, err
		}
	}

	if fb, exists := agent["fallback_model"]; exists && fb != nil {
		fbObj, err := requireObject(fb, "fallback_model")
		if err != nil {
			return summary, err
		}
		if _, err := requireText(fbObj["id"], "fallback_model.id"); err != nil {
			return summary, err
		}
	}

	for _, field := range []string{"system", "description"} {
		if v, exists := agent[field]; exists && v != nil {
			if _, ok := v.(string); !ok {
				return summary, invalidAgent(field + " must be a string or null")
			}
		}
	}

	rawServers, serversExist := agent["mcp_servers"]
	serverList, err := requireList(rawServers, serversExist, "mcp_servers")
	if err != nil {
		return summary, err
	}
	serverSet := make(map[string]bool, len(serverList))
	serverNames := make([]string, 0, len(serverList))
	for i, rawS := range serverList {
		at := fmt.Sprintf("mcp_servers[%d]", i)
		srv, err := requireObject(rawS, at)
		if err != nil {
			return summary, err
		}
		sName, err := requireText(srv["name"], at+".name")
		if err != nil {
			return summary, err
		}
		sType, _ := srv["type"].(string)
		if sType != "url" && sType != "sse" {
			return summary, invalidAgent(at + ".type must be url or sse")
		}
		sURL, _ := srv["url"].(string)
		if !httpURLRegexp.MatchString(sURL) {
			return summary, invalidAgent(at + ".url must be an http(s) URL")
		}
		if tms, hasTMS := srv["timeout_ms"]; hasTMS {
			if _, ok := safePositiveInt(tms); !ok {
				return summary, invalidAgent(at + ".timeout_ms must be a positive integer")
			}
		}
		serverNames = append(serverNames, sName)
		serverSet[sName] = true
	}
	if err := requireUnique(serverNames, "mcp_servers"); err != nil {
		return summary, err
	}

	rawTools, toolsExist := agent["tools"]
	toolList, err := requireList(rawTools, toolsExist, "tools")
	if err != nil {
		return summary, err
	}
	var toolsets []string
	customSet := make(map[string]bool)
	var customNames []string
	var pendingCustomRefs []pendingCustomRef
	for i, rawT := range toolList {
		at := fmt.Sprintf("tools[%d]", i)
		tool, err := requireObject(rawT, at)
		if err != nil {
			return summary, err
		}
		tType, _ := tool["type"].(string)
		switch tType {
		case agentToolsetType:
			toolsets = append(toolsets, agentToolsetType)
			if err := validateToolConfigs(tool, at, true, &pendingCustomRefs); err != nil {
				return summary, err
			}
		case "mcp_toolset":
			srvName, err := requireText(tool["mcp_server_name"], at+".mcp_server_name")
			if err != nil {
				return summary, err
			}
			if !serverSet[srvName] {
				return summary, invalidAgent(at + ".mcp_server_name is not one of mcp_servers")
			}
			toolsets = append(toolsets, "mcp_toolset "+srvName)
			if err := validateToolConfigs(tool, at, false, &pendingCustomRefs); err != nil {
				return summary, err
			}
		case "custom":
			cName, err := requireText(tool["name"], at+".name")
			if err != nil {
				return summary, err
			}
			if _, ok := tool["description"].(string); !ok {
				return summary, invalidAgent(at + ".description must be a string")
			}
			if _, err := requireObject(tool["input_schema"], at+".input_schema"); err != nil {
				return summary, err
			}
			customSet[cName] = true
			customNames = append(customNames, cName)
		default:
			b, _ := json.Marshal(tool["type"])
			return summary, invalidAgent(fmt.Sprintf("%s.type %s is not supported", at, string(b)))
		}
	}
	if err := requireUnique(toolsets, "tools (toolsets)"); err != nil {
		return summary, err
	}
	if err := requireUnique(customNames, "tools (custom tool names)"); err != nil {
		return summary, err
	}
	for _, ref := range pendingCustomRefs {
		for _, n := range ref.names {
			if !customSet[n] {
				b, _ := json.Marshal(n)
				return summary, invalidAgent(fmt.Sprintf("%s references unknown custom tool %s", ref.at, string(b)))
			}
		}
	}

	rawSkills, skillsExist := agent["skills"]
	skillList, err := requireList(rawSkills, skillsExist, "skills")
	if err != nil {
		return summary, err
	}
	skillNames := make([]string, 0, len(skillList))
	for i, rawSk := range skillList {
		at := fmt.Sprintf("skills[%d]", i)
		sk, err := requireObject(rawSk, at)
		if err != nil {
			return summary, err
		}
		skName, err := requireText(sk["name"], at+".name")
		if err != nil {
			return summary, err
		}
		if v, exists := sk["version"]; exists {
			if _, err := requireText(v, at+".version"); err != nil {
				return summary, err
			}
		}
		skillNames = append(skillNames, skName)
	}
	if err := requireUnique(skillNames, "skills"); err != nil {
		return summary, err
	}

	if ma, exists := agent["multiagent"]; exists && ma != nil {
		summary.HasMultiagent = true
		if err := validateMultiagentBlock(ma); err != nil {
			return summary, err
		}
	}

	if metaRaw, exists := agent["metadata"]; exists {
		metaObj, err := requireObject(metaRaw, "metadata")
		if err != nil {
			return summary, err
		}
		for k, v := range metaObj {
			if _, ok := v.(string); !ok {
				return summary, invalidAgent(fmt.Sprintf("metadata.%s must be a string", k))
			}
		}
	}

	if hRaw, exists := agent["harness"]; exists && hRaw != nil {
		hObj, ok := hRaw.(map[string]any)
		if !ok {
			return summary, invalidAgent("harness must be an object")
		}
		hid, ok := hObj["id"].(string)
		if !ok || strings.TrimSpace(hid) == "" {
			return summary, invalidAgent("harness.id must be a non-empty string")
		}
		summary.HarnessID = strings.TrimSpace(hid)
		if vRaw, hasV := hObj["version"]; hasV && vRaw != nil {
			hver, ok := vRaw.(string)
			if !ok || strings.TrimSpace(hver) == "" {
				return summary, invalidAgent("harness.version must be a non-empty string")
			}
			summary.HarnessVersion = strings.TrimSpace(hver)
		}
	}
	return summary, nil
}

func validateToolConfigEntry(v any, at string) (map[string]any, error) {
	cfg, err := requireObject(v, at)
	if err != nil {
		return nil, err
	}
	if en, exists := cfg["enabled"]; exists {
		if _, ok := en.(bool); !ok {
			return nil, invalidAgent(at + ".enabled must be a boolean")
		}
	}
	if pp, exists := cfg["permission_policy"]; exists {
		if _, err := requireObject(pp, at+".permission_policy"); err != nil {
			return nil, err
		}
	}
	return cfg, nil
}

func validateToolConfigs(toolset map[string]any, at string, isAgentToolset bool, pending *[]pendingCustomRef) error {
	if def, exists := toolset["default_config"]; exists {
		if _, err := validateToolConfigEntry(def, at+".default_config"); err != nil {
			return err
		}
	}
	rawCfgs, cfgsExist := toolset["configs"]
	cfgList, err := requireList(rawCfgs, cfgsExist, at+".configs")
	if err != nil {
		return err
	}
	names := make([]string, 0, len(cfgList))
	for i, rawC := range cfgList {
		inner := fmt.Sprintf("%s.configs[%d]", at, i)
		cfg, err := validateToolConfigEntry(rawC, inner)
		if err != nil {
			return err
		}
		name, err := requireText(cfg["name"], inner+".name")
		if err != nil {
			return err
		}
		if tVal, hasType := cfg["type"]; hasType {
			if tStr, ok := tVal.(string); !ok || tStr != name {
				b, _ := json.Marshal(name)
				return invalidAgent(fmt.Sprintf("%s.type must match name %s", inner, string(b)))
			}
		}
		if isAgentToolset && name == "web_search" {
			if err := validateWebSearchConfig(cfg, inner); err != nil {
				return err
			}
		} else if isAgentToolset && name == "web_fetch" {
			if err := validateWebFetchConfig(cfg, inner, pending); err != nil {
				return err
			}
		} else {
			for _, f := range webToolOnlyFields {
				if _, exists := cfg[f]; exists {
					b, _ := json.Marshal(name)
					return invalidAgent(fmt.Sprintf("%s.%s is not valid for tool %s", inner, f, string(b)))
				}
			}
		}
		names = append(names, name)
	}
	return requireUnique(names, at+".configs")
}

func validateDomainList(v any, at string, allowPath bool) error {
	arr, ok := v.([]any)
	if !ok {
		return invalidAgent(at + " must be an array")
	}
	if len(arr) == 0 {
		return invalidAgent(at + " must not be empty (omit the field instead)")
	}
	if len(arr) > maxWebToolDomains {
		return invalidAgent(fmt.Sprintf("%s must contain at most %d entries", at, maxWebToolDomains))
	}
	for i, raw := range arr {
		itemAt := fmt.Sprintf("%s[%d]", at, i)
		entry, ok := raw.(string)
		if !ok || entry == "" {
			return invalidAgent(itemAt + " must be a non-empty string")
		}
		if strings.TrimSpace(entry) != entry || strings.ContainsFunc(entry, unicode.IsSpace) {
			return invalidAgent(itemAt + " must not contain whitespace")
		}
		if strings.Contains(entry, "://") {
			return invalidAgent(itemAt + " must not include a URL scheme")
		}
		if strings.Contains(entry, "*") {
			return invalidAgent(itemAt + " must not contain wildcards")
		}
		if strings.ContainsAny(entry, "?#") {
			return invalidAgent(itemAt + " must not contain query or fragment")
		}
		slash := strings.IndexByte(entry, '/')
		if slash >= 0 && !allowPath {
			return invalidAgent(itemAt + " must be a plain hostname without a path")
		}
		host := entry
		if slash >= 0 {
			host = entry[:slash]
		}
		if strings.Contains(host, ":") {
			return invalidAgent(itemAt + " must not include a port")
		}
		if len(host) == 0 || len(host) > 253 || strings.HasPrefix(host, ".") || strings.HasSuffix(host, ".") {
			return invalidAgent(itemAt + " must be a valid hostname")
		}
		for _, label := range strings.Split(host, ".") {
			if !domainHostLabelRegexp.MatchString(label) {
				return invalidAgent(itemAt + " must be a valid hostname")
			}
		}
		if slash >= 0 {
			pathPart := entry[slash:]
			if slices.Contains(strings.Split(pathPart, "/"), "..") {
				return invalidAgent(itemAt + " path must not contain '..'")
			}
		}
	}
	return nil
}

func validateWebSearchConfig(cfg map[string]any, at string) error {
	if _, exists := cfg["max_content_tokens"]; exists {
		return invalidAgent(at + ".max_content_tokens is only valid for web_fetch")
	}
	if _, exists := cfg["url_sources"]; exists {
		return invalidAgent(at + ".url_sources is only valid for web_fetch")
	}
	_, hasAllow := cfg["allowed_domains"]
	_, hasBlock := cfg["blocked_domains"]
	if hasAllow && hasBlock {
		return invalidAgent(at + " cannot set both allowed_domains and blocked_domains")
	}
	if hasAllow {
		if err := validateDomainList(cfg["allowed_domains"], at+".allowed_domains", true); err != nil {
			return err
		}
	}
	if hasBlock {
		if err := validateDomainList(cfg["blocked_domains"], at+".blocked_domains", true); err != nil {
			return err
		}
	}
	if locRaw, exists := cfg["user_location"]; exists && locRaw != nil {
		loc, err := requireObject(locRaw, at+".user_location")
		if err != nil {
			return err
		}
		for k := range loc {
			if !userLocationAllowedKeys[k] {
				return invalidAgent(fmt.Sprintf("%s.user_location.%s is not supported", at, k))
			}
		}
		if t, _ := loc["type"].(string); t != "approximate" {
			return invalidAgent(at + ".user_location.type must be \"approximate\"")
		}
		for _, f := range []string{"city", "region", "timezone"} {
			if v, exists := loc[f]; exists && v != nil {
				if _, ok := v.(string); !ok {
					return invalidAgent(fmt.Sprintf("%s.user_location.%s must be a string or null", at, f))
				}
			}
		}
		if c, exists := loc["country"]; exists && c != nil {
			cs, ok := c.(string)
			if !ok || !isoCountryRegexp.MatchString(cs) {
				return invalidAgent(at + ".user_location.country must be a two-letter uppercase ISO 3166-1 code")
			}
		}
	}
	return nil
}

func validateWebFetchConfig(cfg map[string]any, at string, pending *[]pendingCustomRef) error {
	if _, exists := cfg["user_location"]; exists {
		return invalidAgent(at + ".user_location is only valid for web_search")
	}
	_, hasAllow := cfg["allowed_domains"]
	_, hasBlock := cfg["blocked_domains"]
	if hasAllow && hasBlock {
		return invalidAgent(at + " cannot set both allowed_domains and blocked_domains")
	}
	if hasAllow {
		if err := validateDomainList(cfg["allowed_domains"], at+".allowed_domains", false); err != nil {
			return err
		}
	}
	if hasBlock {
		if err := validateDomainList(cfg["blocked_domains"], at+".blocked_domains", false); err != nil {
			return err
		}
	}
	if mct, exists := cfg["max_content_tokens"]; exists && mct != nil {
		if _, ok := safePositiveInt(mct); !ok {
			return invalidAgent(at + ".max_content_tokens must be a positive integer")
		}
	}
	if us, exists := cfg["url_sources"]; exists && us != nil {
		if err := validateURLSources(us, at+".url_sources", pending); err != nil {
			return err
		}
	}
	return nil
}

func validateUserInputSource(v any, exists bool, at string) (string, error) {
	if !exists || v == nil {
		return "all", nil
	}
	if s, ok := v.(string); ok && (s == "all" || s == "none") {
		return s, nil
	}
	obj, err := requireObject(v, at)
	if err != nil {
		return "", err
	}
	for k := range obj {
		if k != "type" {
			return "", invalidAgent(fmt.Sprintf("%s.%s is not supported", at, k))
		}
	}
	if s, ok := obj["type"].(string); ok && (s == "all" || s == "none") {
		return s, nil
	}
	return "", invalidAgent(at + ".type must be \"all\" or \"none\"")
}

func validateToolSourceFilter(v any, exists bool, at, kind string, pending *[]pendingCustomRef) (string, error) {
	if !exists || v == nil {
		return "all", nil
	}
	if s, ok := v.(string); ok && (s == "all" || s == "none") {
		return s, nil
	}
	obj, err := requireObject(v, at)
	if err != nil {
		return "", err
	}
	tStr, _ := obj["type"].(string)
	if tStr == "all" || tStr == "none" {
		for k := range obj {
			if k != "type" {
				return "", invalidAgent(fmt.Sprintf("%s.%s is not supported", at, k))
			}
		}
		return tStr, nil
	}
	if tStr == "only" || tStr == "except" {
		for k := range obj {
			if k != "type" && k != "tools" {
				return "", invalidAgent(fmt.Sprintf("%s.%s is not supported", at, k))
			}
		}
		arr, ok := obj["tools"].([]any)
		if !ok || len(arr) == 0 {
			return "", invalidAgent(at + ".tools must be a non-empty array")
		}
		if len(arr) > maxURLSourceTools {
			return "", invalidAgent(fmt.Sprintf("%s.tools must contain at most %d entries", at, maxURLSourceTools))
		}
		names := make([]string, 0, len(arr))
		for i, rawItem := range arr {
			refAt := fmt.Sprintf("%s.tools[%d]", at, i)
			refObj, err := requireObject(rawItem, refAt)
			if err != nil {
				return "", err
			}
			for k := range refObj {
				if k != "type" && k != "name" {
					return "", invalidAgent(fmt.Sprintf("%s.%s is not supported", refAt, k))
				}
			}
			if rt, _ := refObj["type"].(string); rt != "tool_reference" {
				return "", invalidAgent(refAt + ".type must be \"tool_reference\"")
			}
			name, err := requireText(refObj["name"], refAt+".name")
			if err != nil {
				return "", err
			}
			if kind == "server" && !serverToolNames[name] {
				return "", invalidAgent(refAt + ".name must be \"web_search\" or \"web_fetch\"")
			}
			names = append(names, name)
		}
		if err := requireUnique(names, at+".tools"); err != nil {
			return "", err
		}
		if kind == "custom" {
			*pending = append(*pending, pendingCustomRef{at: at + ".tools", names: names})
		}
		return "filtered", nil
	}
	return "", invalidAgent(at + ".type must be \"all\", \"none\", \"only\", or \"except\"")
}

func validateURLSources(v any, at string, pending *[]pendingCustomRef) error {
	sources, err := requireObject(v, at)
	if err != nil {
		return err
	}
	for k := range sources {
		if !urlSourcesAllowedKeys[k] {
			return invalidAgent(fmt.Sprintf("%s.%s is not supported", at, k))
		}
	}
	clientRaw, hasClient := sources["client_tool_results"]
	customRaw, hasCustom := sources["custom_tool_results"]
	if hasClient && clientRaw != nil && hasCustom && customRaw != nil {
		return invalidAgent(at + " cannot set both client_tool_results and custom_tool_results")
	}
	uiRaw, hasUI := sources["user_input"]
	userInput, err := validateUserInputSource(uiRaw, hasUI, at+".user_input")
	if err != nil {
		return err
	}
	srvRaw, hasSrv := sources["server_tool_results"]
	server, err := validateToolSourceFilter(srvRaw, hasSrv, at+".server_tool_results", "server", pending)
	if err != nil {
		return err
	}
	cRaw, cExists, cAt := customRaw, hasCustom, at+".custom_tool_results"
	if hasClient && clientRaw != nil {
		cRaw, cExists, cAt = clientRaw, true, at+".client_tool_results"
	}
	client, err := validateToolSourceFilter(cRaw, cExists, cAt, "custom", pending)
	if err != nil {
		return err
	}
	trRaw, hasTR := sources["tool_results"]
	mcpRaw, hasMCP := sources["mcp_tool_results"]
	hasExtended := hasTR || hasMCP
	toolResults, err := validateToolSourceFilter(trRaw, hasTR, at+".tool_results", "other", pending)
	if err != nil {
		return err
	}
	mcpResults, err := validateToolSourceFilter(mcpRaw, hasMCP, at+".mcp_tool_results", "other", pending)
	if err != nil {
		return err
	}
	allNone := userInput == "none" && server == "none" && client == "none"
	if hasExtended {
		allNone = allNone && toolResults == "none" && mcpResults == "none"
	}
	if allNone {
		return invalidAgent(at + " cannot disable all URL sources")
	}
	return nil
}

func validateMultiagentRefs(listRaw any, exists bool, at string) (int, error) {
	items, err := requireList(listRaw, exists, at)
	if err != nil {
		return 0, err
	}
	if len(items) > maxPredefinedAgents {
		return 0, invalidAgent(fmt.Sprintf("%s must list at most %d agents", at, maxPredefinedAgents))
	}
	ids := make([]string, 0, len(items))
	selves := 0
	for i, raw := range items {
		inner := fmt.Sprintf("%s[%d]", at, i)
		if s, ok := raw.(string); ok {
			if _, err := requireKey(s, inner); err != nil {
				return 0, err
			}
			ids = append(ids, s)
			continue
		}
		refObj, err := requireObject(raw, inner)
		if err != nil {
			return 0, err
		}
		rType, _ := refObj["type"].(string)
		if rType == "self" {
			selves++
			continue
		}
		if rType != "agent" {
			return 0, invalidAgent(inner + ".type must be agent or self")
		}
		id, err := requireKey(refObj["id"], inner+".id")
		if err != nil {
			return 0, err
		}
		if ver, hasVer := refObj["version"]; hasVer {
			if _, ok := safePositiveInt(ver); !ok {
				return 0, invalidAgent(inner + ".version must be a positive integer")
			}
		}
		ids = append(ids, id)
	}
	if err := requireUnique(ids, at); err != nil {
		return 0, err
	}
	if selves > 1 {
		return 0, invalidAgent(at + " must list {type: self} at most once")
	}
	return len(items), nil
}

func validateMultiagentBlock(v any) error {
	block, err := requireObject(v, "multiagent")
	if err != nil {
		return err
	}
	mType, _ := block["type"].(string)
	if mType == "coordinator" {
		rawAgents, exists := block["agents"]
		n, err := validateMultiagentRefs(rawAgents, exists, "multiagent.agents")
		if err != nil {
			return err
		}
		if n < 1 {
			return invalidAgent(fmt.Sprintf("multiagent.agents must list 1 to %d agents", maxPredefinedAgents))
		}
		return nil
	}
	if mType != "multiagent_20261001" {
		return invalidAgent("multiagent.type must be multiagent_20261001 or coordinator")
	}
	for _, unsupported := range []string{"workflows", "advisor"} {
		if rawU, exists := block[unsupported]; exists {
			uObj, err := requireObject(rawU, "multiagent."+unsupported)
			if err != nil {
				return err
			}
			if t, _ := uObj["type"].(string); t != "disabled" {
				return invalidAgent(fmt.Sprintf("multiagent.%s is not supported", unsupported))
			}
		}
	}
	subRaw, exists := block["subagents"]
	if !exists {
		return nil
	}
	sub, err := requireObject(subRaw, "multiagent.subagents")
	if err != nil {
		return err
	}
	subType, hasSubType := sub["type"]
	subTypeStr, _ := subType.(string)
	if hasSubType && subTypeStr != "enabled" && subTypeStr != "disabled" {
		return invalidAgent("multiagent.subagents.type must be enabled or disabled")
	}
	inlineStr := "enabled"
	if inRaw, hasIn := sub["inline_agents"]; hasIn {
		inObj, err := requireObject(inRaw, "multiagent.subagents.inline_agents")
		if err != nil {
			return err
		}
		inlineStr, _ = inObj["type"].(string)
		if inlineStr != "enabled" && inlineStr != "disabled" {
			return invalidAgent("multiagent.subagents.inline_agents.type must be enabled or disabled")
		}
	}
	preRaw, hasPre := sub["predefined_agents"]
	listed, err := validateMultiagentRefs(preRaw, hasPre, "multiagent.subagents.predefined_agents")
	if err != nil {
		return err
	}
	if subTypeStr != "disabled" && inlineStr == "disabled" && listed == 0 {
		return invalidAgent("multiagent.subagents.predefined_agents must list at least one agent when inline_agents is disabled")
	}
	return nil
}

// MySQLAgentRegistry implements contracts.AgentRegistry + control-plane CRUD over agent_heads/agents/session_agents.
type MySQLAgentRegistry struct {
	db     *sql.DB
	outbox *OutboxStore
	clock  func() int64
}

func NewAgentRegistry(db *sql.DB, clock func() int64) *MySQLAgentRegistry {
	return &MySQLAgentRegistry{db: db, clock: clock}
}

func (r *MySQLAgentRegistry) SetOutbox(o *OutboxStore) { r.outbox = o }

func (r *MySQLAgentRegistry) nowMs(ctx context.Context) (int64, error) {
	if r.clock != nil {
		return r.clock(), nil
	}
	return queryDBNowMs(ctx, r.db)
}

func normGroup(groupID string) string {
	if groupID == "" {
		return "default"
	}
	return groupID
}

func (r *MySQLAgentRegistry) GetAgent(ctx context.Context, groupID string, ref contracts.AgentRef) (contracts.RawJSON, error) {
	groupID = normGroup(groupID)
	var body string
	var err error
	if ref.Version != nil {
		err = r.db.QueryRowContext(ctx,
			`SELECT body FROM agents WHERE group_id = ? AND agent_id = ? AND version = ?`,
			groupID, ref.ID, *ref.Version,
		).Scan(&body)
	} else {
		err = r.db.QueryRowContext(ctx,
			`SELECT body FROM agents WHERE group_id = ? AND agent_id = ? ORDER BY version DESC LIMIT 1`,
			groupID, ref.ID,
		).Scan(&body)
	}
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if _, err := ValidateAgentSnapshot(contracts.RawJSON(body)); err != nil {
		return nil, err
	}
	return contracts.RawJSON(body), nil
}

func (r *MySQLAgentRegistry) GetSessionAgent(ctx context.Context, sessionID string) (contracts.RawJSON, error) {
	var groupID, agentID string
	var version int64
	err := r.db.QueryRowContext(ctx,
		`SELECT group_id, agent_id, version FROM session_agents WHERE session_id = ?`,
		sessionID,
	).Scan(&groupID, &agentID, &version)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return r.GetAgent(ctx, groupID, contracts.AgentRef{ID: agentID, Version: &version})
}

func extractPredefinedRefsFromRaw(raw contracts.RawJSON) ([]any, string, bool) {
	val, err := decodeJSONWithNumbers(raw)
	if err != nil {
		return nil, "", false
	}
	m, ok := val.(map[string]any)
	if !ok {
		return nil, "", false
	}
	ma, ok := m["multiagent"].(map[string]any)
	if !ok || ma == nil {
		return nil, "", false
	}
	mType, _ := ma["type"].(string)
	if mType == "coordinator" {
		arr, _ := ma["agents"].([]any)
		return arr, "coordinator", true
	}
	sub, _ := ma["subagents"].(map[string]any)
	if sub == nil {
		return nil, "", false
	}
	arr, _ := sub["predefined_agents"].([]any)
	return arr, "multiagent", true
}

func (r *MySQLAgentRegistry) pinSubagentsRaw(ctx context.Context, groupID string, summary ParsedAgentSummary, raw contracts.RawJSON, existingRaw contracts.RawJSON) (contracts.RawJSON, error) {
	refs, mode, ok := extractPredefinedRefsFromRaw(raw)
	if !ok || len(refs) == 0 {
		return raw, nil
	}
	prevPinned := make(map[string]int64)
	if len(existingRaw) > 0 {
		if exRefs, _, exOK := extractPredefinedRefsFromRaw(existingRaw); exOK {
			for _, er := range exRefs {
				if rm, ok := er.(map[string]any); ok && rm["type"] == "agent" {
					id, _ := rm["id"].(string)
					if ver, ok := safePositiveInt(rm["version"]); ok && id != "" {
						prevPinned[id] = ver
					}
				}
			}
		}
	}

	type pinnedRefJSON struct {
		Type    string `json:"type"`
		ID      string `json:"id,omitempty"`
		Version int64  `json:"version,omitempty"`
	}
	names := make(map[string]string)
	outRefs := make([]pinnedRefJSON, 0, len(refs))
	for _, ref := range refs {
		if rm, ok := ref.(map[string]any); ok && rm["type"] == "self" {
			names[summary.Name] = "self"
			outRefs = append(outRefs, pinnedRefJSON{Type: "self"})
			continue
		}
		var id string
		var verPtr *int64
		if s, ok := ref.(string); ok {
			id = s
		} else if rm, ok := ref.(map[string]any); ok {
			id, _ = rm["id"].(string)
			if v, ok := safePositiveInt(rm["version"]); ok {
				verPtr = &v
			}
		}
		if verPtr == nil {
			if prev, exists := prevPinned[id]; exists {
				p := prev
				verPtr = &p
			}
		}
		foundRaw, err := r.GetAgent(ctx, groupID, contracts.AgentRef{ID: id, Version: verPtr})
		if err != nil {
			return nil, err
		}
		label := id
		if verPtr != nil {
			label = fmt.Sprintf("%s@%d", id, *verPtr)
		}
		if len(foundRaw) == 0 {
			return nil, invalidAgent(fmt.Sprintf("predefined agent %s does not exist", label))
		}
		foundSum, err := ValidateAgentSnapshot(foundRaw)
		if err != nil {
			return nil, err
		}
		if foundSum.HasMultiagent {
			return nil, invalidAgent(fmt.Sprintf("predefined agent %s has multiagent set; subagents cannot delegate further", label))
		}
		if clash, exists := names[foundSum.Name]; exists {
			nb, _ := json.Marshal(foundSum.Name)
			return nil, invalidAgent(fmt.Sprintf("predefined agents %s and %s are both named %s", clash, id, string(nb)))
		}
		names[foundSum.Name] = id
		outRefs = append(outRefs, pinnedRefJSON{Type: "agent", ID: foundSum.ID, Version: foundSum.Version})
	}

	topObj, err := ParseOrderedObject(raw)
	if err != nil {
		return nil, err
	}
	maObj, err := ParseOrderedObject(topObj.Fields["multiagent"])
	if err != nil {
		return nil, err
	}
	outBytes, err := json.Marshal(outRefs)
	if err != nil {
		return nil, err
	}
	if mode == "coordinator" {
		maObj.Set("agents", outBytes)
	} else {
		subObj, err := ParseOrderedObject(maObj.Fields["subagents"])
		if err != nil {
			return nil, err
		}
		subObj.Set("predefined_agents", outBytes)
		subBytes, err := subObj.MarshalRaw()
		if err != nil {
			return nil, err
		}
		maObj.Set("subagents", subBytes)
	}
	maBytes, err := maObj.MarshalRaw()
	if err != nil {
		return nil, err
	}
	topObj.Set("multiagent", maBytes)
	return topObj.MarshalRaw()
}

func (r *MySQLAgentRegistry) PutAgent(ctx context.Context, groupID, agentID string, version int64, snapshot contracts.RawJSON) error {
	groupID = normGroup(groupID)
	summary, err := ValidateAgentSnapshot(snapshot)
	if err != nil {
		return err
	}
	if agentID != "" && summary.ID != agentID {
		return invalidAgent("snapshot.id must match agentID")
	}
	if version > 0 && summary.Version != version {
		return invalidAgent("snapshot.version must match version")
	}

	existing, err := r.GetAgent(ctx, groupID, contracts.AgentRef{ID: summary.ID, Version: &summary.Version})
	if err != nil {
		return err
	}
	pinnedRaw, err := r.pinSubagentsRaw(ctx, groupID, summary, snapshot, existing)
	if err != nil {
		return err
	}
	now, err := r.nowMs(ctx)
	if err != nil {
		return err
	}
	if _, err := r.db.ExecContext(ctx,
		`INSERT IGNORE INTO agents (agent_id, version, group_id, harness_id, harness_version, body, created_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?)`,
		summary.ID, summary.Version, groupID, summary.HarnessID, summary.HarnessVersion, string(pinnedRaw), now,
	); err != nil {
		return err
	}
	stored, err := r.GetAgent(ctx, groupID, contracts.AgentRef{ID: summary.ID, Version: &summary.Version})
	if err != nil {
		return err
	}
	if len(stored) == 0 {
		return &AgentConflictError{Message: fmt.Sprintf("Agent %s@%d is already published with different content.", summary.ID, summary.Version)}
	}
	c1, err1 := CanonicalJSON(stored)
	c2, err2 := CanonicalJSON(pinnedRaw)
	if err1 != nil || err2 != nil || c1 != c2 {
		return &AgentConflictError{Message: fmt.Sprintf("Agent %s@%d is already published with different content.", summary.ID, summary.Version)}
	}
	_, err = r.db.ExecContext(ctx,
		`INSERT INTO agent_heads (agent_id, group_id, latest_version, name, created_at, updated_at)
		 VALUES (?, ?, ?, ?, ?, ?)
		 ON DUPLICATE KEY UPDATE
		   latest_version = IF(group_id = VALUES(group_id) AND VALUES(latest_version) > latest_version, VALUES(latest_version), latest_version),
		   name = IF(group_id = VALUES(group_id) AND VALUES(latest_version) >= latest_version, VALUES(name), name),
		   updated_at = IF(group_id = VALUES(group_id), VALUES(updated_at), updated_at)`,
		summary.ID, groupID, summary.Version, summary.Name, now, now,
	)
	return err
}

func (r *MySQLAgentRegistry) BindSessionAgent(ctx context.Context, groupID, sessionID string, ref contracts.AgentRef) (contracts.RawJSON, error) {
	groupID = normGroup(groupID)
	var existingGroup, existingID string
	var existingVer int64
	err := r.db.QueryRowContext(ctx,
		`SELECT group_id, agent_id, version FROM session_agents WHERE session_id = ?`,
		sessionID,
	).Scan(&existingGroup, &existingID, &existingVer)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	hasExisting := err == nil
	if hasExisting && existingGroup != groupID {
		return nil, &AgentConflictError{Message: fmt.Sprintf("Session %s is already bound in another group.", sessionID)}
	}

	target := ref
	if hasExisting && existingID == ref.ID && ref.Version == nil {
		v := existingVer
		target.Version = &v
	}
	agentRaw, err := r.GetAgent(ctx, groupID, target)
	if err != nil {
		return nil, err
	}
	if len(agentRaw) == 0 {
		return nil, &AgentNotFoundError{Ref: ref}
	}
	summary, err := ValidateAgentSnapshot(agentRaw)
	if err != nil {
		return nil, err
	}

	if _, err := r.db.ExecContext(ctx,
		`INSERT IGNORE INTO session_agents (session_id, group_id, agent_id, version) VALUES (?, ?, ?, ?)`,
		sessionID, groupID, summary.ID, summary.Version,
	); err != nil {
		return nil, err
	}

	var boundID string
	var boundVer int64
	if err := r.db.QueryRowContext(ctx,
		`SELECT agent_id, version FROM session_agents WHERE session_id = ? AND group_id = ?`,
		sessionID, groupID,
	).Scan(&boundID, &boundVer); err != nil {
		return nil, err
	}
	if boundID == summary.ID && boundVer == summary.Version {
		return agentRaw, nil
	}
	if boundID == ref.ID && ref.Version == nil {
		v := boundVer
		return r.GetAgent(ctx, groupID, contracts.AgentRef{ID: boundID, Version: &v})
	}
	return nil, &AgentConflictError{Message: fmt.Sprintf("Session %s is already bound to agent %s@%d.", sessionID, boundID, boundVer)}
}

// AgentHeadRecord stores mutable metadata alongside immutable agent version snapshots.
// AgentHeadRecord is an agent at one of its versions: Version and Body are that version,
// and UpdatedAt is when it was made (for the latest version, when the agent last changed).
type AgentHeadRecord struct {
	AgentID       string
	GroupID       string
	LatestVersion int64
	Version       int64
	Name          string
	ArchivedAt    *int64
	CreatedAt     int64
	UpdatedAt     int64
	Body          contracts.RawJSON
}

// CreateOrUpdateAgent creates version 1 or publishes version latest+1 in a single transaction.
func (r *MySQLAgentRegistry) CreateOrUpdateAgent(ctx context.Context, groupID, agentID string, expectedVersion *int64, buildSnapshot func(agentID string, version int64) (contracts.RawJSON, error)) (*AgentHeadRecord, error) {
	groupID = normGroup(groupID)
	tx, err := r.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()

	now, err := r.nowMs(ctx)
	if err != nil {
		return nil, err
	}
	var outIDs []int64
	rec, err := r.createOrUpdateAgentTx(ctx, tx, groupID, agentID, expectedVersion, buildSnapshot, now, &outIDs)
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	if r.outbox != nil && len(outIDs) > 0 {
		r.outbox.Notify(outIDs...)
	}
	return rec, nil
}

func (r *MySQLAgentRegistry) createOrUpdateAgentTx(ctx context.Context, tx *sql.Tx, groupID, agentID string, expectedVersion *int64, buildSnapshot func(agentID string, version int64) (contracts.RawJSON, error), now int64, outIDs *[]int64) (*AgentHeadRecord, error) {
	var head AgentHeadRecord
	var version int64 = 1
	if expectedVersion != nil || agentID != "" {
		var arch sql.NullInt64
		err := tx.QueryRowContext(ctx,
			`SELECT agent_id, group_id, latest_version, name, archived_at, created_at, updated_at
			 FROM agent_heads WHERE agent_id = ? AND group_id = ? FOR UPDATE`,
			agentID, groupID,
		).Scan(&head.AgentID, &head.GroupID, &head.LatestVersion, &head.Name, &arch, &head.CreatedAt, &head.UpdatedAt)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}
		if errors.Is(err, sql.ErrNoRows) && expectedVersion != nil {
			return nil, &AgentNotFoundError{Ref: contracts.AgentRef{ID: agentID}}
		}
		if err == nil {
			if arch.Valid {
				return nil, &InvalidInputError{Message: fmt.Sprintf("Agent %s is archived.", agentID)}
			}
			if expectedVersion != nil && *expectedVersion != head.LatestVersion {
				return nil, &AgentConflictError{Message: fmt.Sprintf("Agent %s is at version %d, expected %d.", agentID, head.LatestVersion, *expectedVersion)}
			}
			version = head.LatestVersion + 1
		}
	}

	if agentID == "" {
		agentID = newRandomID("agent")
	}
	raw, err := buildSnapshot(agentID, version)
	if err != nil {
		return nil, err
	}
	summary, err := ValidateAgentSnapshot(raw)
	if err != nil {
		return nil, err
	}
	pinnedRaw, err := r.pinSubagentsRaw(ctx, groupID, summary, raw, nil)
	if err != nil {
		return nil, err
	}

	if version == 1 && head.AgentID == "" {
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO agent_heads (agent_id, group_id, latest_version, name, created_at, updated_at)
			 VALUES (?, ?, ?, ?, ?, ?)`,
			agentID, groupID, version, summary.Name, now, now,
		); err != nil {
			return nil, err
		}
		head.CreatedAt = now
	} else {
		if _, err := tx.ExecContext(ctx,
			`UPDATE agent_heads SET latest_version = ?, name = ?, updated_at = ?
			 WHERE agent_id = ? AND group_id = ?`,
			version, summary.Name, now, agentID, groupID,
		); err != nil {
			return nil, err
		}
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO agents (agent_id, version, group_id, harness_id, harness_version, body, created_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?)`,
		agentID, version, groupID, summary.HarnessID, summary.HarnessVersion, string(pinnedRaw), now,
	); err != nil {
		return nil, err
	}
	evType := "agent.created"
	if version > 1 {
		evType = "agent.updated"
	}
	if err := enqueueAndCollectOutboxTx(ctx, tx, r.outbox, outIDs, groupID, evType, "agent", agentID, map[string]any{"version": version}, now); err != nil {
		return nil, err
	}
	return &AgentHeadRecord{
		AgentID:       agentID,
		GroupID:       groupID,
		LatestVersion: version,
		Version:       version,
		Name:          summary.Name,
		CreatedAt:     head.CreatedAt,
		UpdatedAt:     now,
		Body:          pinnedRaw,
	}, nil
}

func (r *MySQLAgentRegistry) GetAgentHead(ctx context.Context, groupID, agentID string, version *int64) (*AgentHeadRecord, error) {
	groupID = normGroup(groupID)
	var rec AgentHeadRecord
	var arch sql.NullInt64
	err := r.db.QueryRowContext(ctx,
		`SELECT agent_id, group_id, latest_version, name, archived_at, created_at, updated_at
		 FROM agent_heads WHERE agent_id = ? AND group_id = ?`,
		agentID, groupID,
	).Scan(&rec.AgentID, &rec.GroupID, &rec.LatestVersion, &rec.Name, &arch, &rec.CreatedAt, &rec.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, &AgentNotFoundError{Ref: contracts.AgentRef{ID: agentID, Version: version}}
	}
	if err != nil {
		return nil, err
	}
	if arch.Valid {
		v := arch.Int64
		rec.ArchivedAt = &v
	}
	rec.Version = rec.LatestVersion
	if version != nil {
		rec.Version = *version
	}
	var body string
	var madeAt int64
	err = r.db.QueryRowContext(ctx,
		`SELECT body, created_at FROM agents WHERE group_id = ? AND agent_id = ? AND version = ?`,
		groupID, agentID, rec.Version,
	).Scan(&body, &madeAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, &AgentNotFoundError{Ref: contracts.AgentRef{ID: agentID, Version: version}}
	}
	if err != nil {
		return nil, err
	}
	if _, err := ValidateAgentSnapshot(contracts.RawJSON(body)); err != nil {
		return nil, err
	}
	if rec.Version != rec.LatestVersion {
		rec.UpdatedAt = madeAt
	}
	rec.Body = contracts.RawJSON(body)
	return &rec, nil
}

// ListAgentVersions returns the versions of an agent, newest first. page is the cursor a
// previous call returned.
func (r *MySQLAgentRegistry) ListAgentVersions(ctx context.Context, groupID, agentID string, limit int, page string) ([]AgentHeadRecord, string, error) {
	head, err := r.GetAgentHead(ctx, groupID, agentID, nil)
	if err != nil {
		return nil, "", err
	}
	if limit <= 0 || limit > 100 {
		limit = 20
	}
	before := head.LatestVersion + 1
	if p := strings.TrimSpace(page); p != "" {
		if before, err = strconv.ParseInt(p, 10, 64); err != nil {
			return nil, "", &InvalidCursorError{Message: "invalid agent version page cursor"}
		}
	}
	rows, err := r.db.QueryContext(ctx,
		`SELECT version, body, created_at FROM agents
		 WHERE group_id = ? AND agent_id = ? AND version < ?
		 ORDER BY version DESC LIMIT ?`,
		head.GroupID, agentID, before, limit+1,
	)
	if err != nil {
		return nil, "", err
	}
	defer rows.Close()
	var out []AgentHeadRecord
	for rows.Next() {
		rec := *head
		var body string
		var madeAt int64
		if err := rows.Scan(&rec.Version, &body, &madeAt); err != nil {
			return nil, "", err
		}
		if rec.Version != head.LatestVersion {
			rec.UpdatedAt = madeAt
		}
		rec.Body = contracts.RawJSON(body)
		out = append(out, rec)
	}
	if err := rows.Err(); err != nil {
		return nil, "", err
	}
	next := ""
	if len(out) > limit {
		out = out[:limit]
		next = strconv.FormatInt(out[limit-1].Version, 10)
	}
	return out, next, nil
}

func (r *MySQLAgentRegistry) ListAgents(ctx context.Context, groupID string, includeArchived bool, limit int) ([]AgentHeadRecord, error) {
	groupID = normGroup(groupID)
	if limit <= 0 || limit > 100 {
		limit = 20
	}
	q := `SELECT ah.agent_id, ah.group_id, ah.latest_version, ah.name, ah.archived_at, ah.created_at, ah.updated_at, a.body
	      FROM agent_heads ah
	      JOIN agents a ON a.agent_id = ah.agent_id AND a.version = ah.latest_version
	      WHERE ah.group_id = ?`
	if !includeArchived {
		q += ` AND ah.archived_at IS NULL`
	}
	q += ` ORDER BY ah.updated_at DESC, ah.agent_id DESC LIMIT ?`
	rows, err := r.db.QueryContext(ctx, q, groupID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []AgentHeadRecord
	for rows.Next() {
		var rec AgentHeadRecord
		var arch sql.NullInt64
		var body string
		if err := rows.Scan(&rec.AgentID, &rec.GroupID, &rec.LatestVersion, &rec.Name, &arch, &rec.CreatedAt, &rec.UpdatedAt, &body); err != nil {
			return nil, err
		}
		if arch.Valid {
			v := arch.Int64
			rec.ArchivedAt = &v
		}
		rec.Version = rec.LatestVersion
		rec.Body = contracts.RawJSON(body)
		out = append(out, rec)
	}
	return out, rows.Err()
}

func (r *MySQLAgentRegistry) ArchiveAgent(ctx context.Context, groupID, agentID string) (*AgentHeadRecord, error) {
	groupID = normGroup(groupID)
	now, err := r.nowMs(ctx)
	if err != nil {
		return nil, err
	}
	var outIDs []int64
	if err := withTx(ctx, r.db, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx,
			`UPDATE agent_heads SET archived_at = COALESCE(archived_at, ?), updated_at = ?
			 WHERE agent_id = ? AND group_id = ?`,
			now, now, agentID, groupID,
		)
		if err != nil {
			return err
		}
		n, _ := res.RowsAffected()
		if n == 0 {
			return &AgentNotFoundError{Ref: contracts.AgentRef{ID: agentID}}
		}
		return enqueueAndCollectOutboxTx(ctx, tx, r.outbox, &outIDs, groupID, "agent.archived", "agent", agentID, nil, now)
	}); err != nil {
		return nil, err
	}
	if r.outbox != nil && len(outIDs) > 0 {
		r.outbox.Notify(outIDs...)
	}
	return r.GetAgentHead(ctx, groupID, agentID, nil)
}

// MySQLSkillRegistry implements contracts.SkillRegistry backed by skill_heads and skills.
type MySQLSkillRegistry struct {
	db     *sql.DB
	outbox *OutboxStore
	clock  func() int64
}

func NewSkillRegistry(db *sql.DB, clock func() int64) *MySQLSkillRegistry {
	return &MySQLSkillRegistry{db: db, clock: clock}
}

func (r *MySQLSkillRegistry) SetOutbox(o *OutboxStore) { r.outbox = o }

func (r *MySQLSkillRegistry) nowMs(ctx context.Context) (int64, error) {
	if r.clock != nil {
		return r.clock(), nil
	}
	return queryDBNowMs(ctx, r.db)
}

func (r *MySQLSkillRegistry) PutSkill(ctx context.Context, groupID string, record contracts.SkillRecord) error {
	groupID = normGroup(groupID)
	if !skillSlugRegexp.MatchString(record.Name) {
		return &InvalidInputError{Message: "skill name must be a valid slug matching ^[a-z0-9][a-z0-9-]{0,63}$"}
	}
	if record.Version == "" || len(record.Version) > maxAgentKeyLen {
		return &InvalidInputError{Message: "skill version must be 1..191 characters"}
	}
	now, err := r.nowMs(ctx)
	if err != nil {
		return err
	}
	skillID := newRandomID("skill")
	if _, err := r.db.ExecContext(ctx,
		`INSERT INTO skill_heads (skill_id, group_id, name, display_name, source_type, latest_version, active_guard, created_at, updated_at)
		 VALUES (?, ?, ?, ?, 'custom', ?, '', ?, ?)
		 ON DUPLICATE KEY UPDATE skill_id = skill_id`,
		skillID, groupID, record.Name, record.Name, record.Version, now, now,
	); err != nil {
		return err
	}
	if err := r.db.QueryRowContext(ctx,
		`SELECT skill_id FROM skill_heads WHERE group_id = ? AND name = ? AND active_guard = '' AND deleted_at IS NULL`,
		groupID, record.Name,
	).Scan(&skillID); err != nil {
		return err
	}

	res, err := r.db.ExecContext(ctx,
		`INSERT IGNORE INTO skills (skill_id, group_id, name, version, description, skill_md, active_guard, created_at)
		 VALUES (?, ?, ?, ?, ?, ?, '', ?)`,
		skillID, groupID, record.Name, record.Version, record.Description, record.SkillMd, now,
	)
	if err != nil {
		return err
	}
	inserted, _ := res.RowsAffected()
	if inserted > 0 {
		if _, err := r.db.ExecContext(ctx,
			`UPDATE skill_heads SET latest_version = ?, updated_at = ? WHERE skill_id = ? AND group_id = ?`,
			record.Version, now, skillID, groupID,
		); err != nil {
			return err
		}
		return nil
	}

	var storedDesc, storedMd string
	if err := r.db.QueryRowContext(ctx,
		`SELECT description, skill_md FROM skills WHERE group_id = ? AND name = ? AND version = ? AND active_guard = '' AND deleted_at IS NULL`,
		groupID, record.Name, record.Version,
	).Scan(&storedDesc, &storedMd); err != nil {
		return err
	}
	if storedDesc != record.Description || storedMd != record.SkillMd {
		return &SkillConflictError{Skill: record.Name, Version: record.Version}
	}
	return nil
}

func (r *MySQLSkillRegistry) GetSkills(ctx context.Context, groupID string, refs []contracts.SkillRef) ([]contracts.SkillRecord, error) {
	groupID = normGroup(groupID)
	out := make([]contracts.SkillRecord, 0, len(refs))
	for _, ref := range refs {
		var rec contracts.SkillRecord
		var err error
		skid := strings.TrimSpace(ref.SkillID)
		if skid != "" {
			verRec, vErr := r.GetSkillVersion(ctx, groupID, skid, ref.Version)
			if vErr != nil {
				if errors.As(vErr, new(*ResourceNotFoundError)) {
					continue
				}
				return nil, vErr
			}
			rec = contracts.SkillRecord{
				Name:        verRec.Name,
				Version:     verRec.ID,
				Description: verRec.Description,
				SkillMd:     verRec.SkillMd,
			}
			out = append(out, rec)
			continue
		}
		head, hErr := r.GetSkillByIDOrName(ctx, groupID, strings.TrimSpace(ref.Name))
		if hErr == nil {
			verRec, vErr := r.GetSkillVersion(ctx, groupID, head.SkillID, ref.Version)
			if vErr == nil {
				rec = contracts.SkillRecord{
					Name:        verRec.Name,
					Version:     verRec.ID,
					Description: verRec.Description,
					SkillMd:     verRec.SkillMd,
				}
				out = append(out, rec)
				continue
			}
			if !errors.As(vErr, new(*ResourceNotFoundError)) {
				return nil, vErr
			}
		} else if !errors.As(hErr, new(*ResourceNotFoundError)) {
			return nil, hErr
		}
		if ref.Version != "" && ref.Version != "latest" {
			err = r.db.QueryRowContext(ctx,
				`SELECT name, version, description, skill_md FROM skills
				 WHERE group_id = ? AND name = ? AND version = ? AND deleted_at IS NULL`,
				groupID, ref.Name, ref.Version,
			).Scan(&rec.Name, &rec.Version, &rec.Description, &rec.SkillMd)
		} else {
			err = r.db.QueryRowContext(ctx,
				`SELECT name, version, description, skill_md FROM skills
				 WHERE group_id = ? AND name = ? AND deleted_at IS NULL ORDER BY seq DESC LIMIT 1`,
				groupID, ref.Name,
			).Scan(&rec.Name, &rec.Version, &rec.Description, &rec.SkillMd)
		}
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return nil, err
		}
		out = append(out, rec)
	}
	for i := range out {
		out[i].MountPath = skillMountPath(skillSlugFromName(out[i].Name))
	}
	return out, nil
}

// EnvironmentRecord mirrors an environments row.
type EnvironmentRecord struct {
	EnvID          string            `json:"id"`
	GroupID        string            `json:"-"`
	Name           string            `json:"name"`
	Description    string            `json:"description"`
	Kind           string            `json:"kind"`
	ConfigJSON     contracts.RawJSON `json:"config"`
	NetworkingJSON contracts.RawJSON `json:"networking"`
	ActiveBuildID  string            `json:"active_build_id,omitempty"`
	LatestBuildID  string            `json:"latest_build_id,omitempty"`
	Revision       int               `json:"revision"`
	MetadataJSON   contracts.RawJSON `json:"metadata,omitempty"`
	ArchivedAt     *int64            `json:"archived_at,omitempty"`
	CreatedAt      int64             `json:"created_at"`
	UpdatedAt      int64             `json:"updated_at"`
}

type EnvironmentStore struct {
	db     *sql.DB
	outbox *OutboxStore
	clock  func() int64
}

func NewEnvironmentStore(db *sql.DB, clock func() int64) *EnvironmentStore {
	return &EnvironmentStore{db: db, clock: clock}
}

func (s *EnvironmentStore) SetOutbox(o *OutboxStore) { s.outbox = o }

func (s *EnvironmentStore) nowMs(ctx context.Context) (int64, error) {
	if s.clock != nil {
		return s.clock(), nil
	}
	return queryDBNowMs(ctx, s.db)
}

func (s *EnvironmentStore) Create(ctx context.Context, groupID, name, description, kind string, configJSON, networkingJSON, metadataJSON contracts.RawJSON) (*EnvironmentRecord, error) {
	groupID = normGroup(groupID)
	now, err := s.nowMs(ctx)
	if err != nil {
		return nil, err
	}
	var id string
	var outIDs []int64
	if err := withTx(ctx, s.db, func(tx *sql.Tx) error {
		id, err = s.createTx(ctx, tx, groupID, name, description, kind, configJSON, networkingJSON, metadataJSON, now, &outIDs)
		return err
	}); err != nil {
		return nil, err
	}
	if s.outbox != nil && len(outIDs) > 0 {
		s.outbox.Notify(outIDs...)
	}
	return s.Get(ctx, groupID, id)
}

// createTx writes a new environment and returns its id.
func (s *EnvironmentStore) createTx(ctx context.Context, tx *sql.Tx, groupID, name, description, kind string, configJSON, networkingJSON, metadataJSON contracts.RawJSON, now int64, outIDs *[]int64) (string, error) {
	if kind == "" {
		kind = "cloud"
	}
	if len(configJSON) == 0 {
		configJSON = contracts.RawJSON(`{}`)
	}
	if len(networkingJSON) == 0 {
		// As in Managed Agents: a create request that omits networking gets unrestricted.
		networkingJSON = contracts.RawJSON(`{"type":"unrestricted"}`)
	}
	if len(metadataJSON) == 0 {
		metadataJSON = contracts.RawJSON(`{}`)
	}
	id := newRandomID("env")
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO environments (env_id, group_id, name, description, kind, config_json, networking_json, revision, metadata_json, created_at, updated_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, 1, ?, ?, ?)`,
		id, groupID, name, description, kind, string(configJSON), string(networkingJSON), string(metadataJSON), now, now,
	); err != nil {
		return "", err
	}
	return id, enqueueAndCollectOutboxTx(ctx, tx, s.outbox, outIDs, groupID, "environment.created", "environment", id, nil, now)
}

func scanEnvironmentRow(scanner interface{ Scan(...any) error }) (*EnvironmentRecord, error) {
	var rec EnvironmentRecord
	var cfg, net, meta sql.NullString
	var arch sql.NullInt64
	err := scanner.Scan(
		&rec.EnvID, &rec.GroupID, &rec.Name, &rec.Description, &rec.Kind,
		&cfg, &net, &rec.ActiveBuildID, &rec.LatestBuildID, &rec.Revision,
		&meta, &arch, &rec.CreatedAt, &rec.UpdatedAt,
	)
	if err != nil {
		return nil, err
	}
	rec.ConfigJSON = contracts.RawJSON(cfg.String)
	rec.NetworkingJSON = contracts.RawJSON(net.String)
	if meta.Valid {
		rec.MetadataJSON = contracts.RawJSON(meta.String)
	} else {
		rec.MetadataJSON = contracts.RawJSON(`{}`)
	}
	if arch.Valid {
		v := arch.Int64
		rec.ArchivedAt = &v
	}
	return &rec, nil
}

func (s *EnvironmentStore) Get(ctx context.Context, groupID, envID string) (*EnvironmentRecord, error) {
	groupID = normGroup(groupID)
	row := s.db.QueryRowContext(ctx,
		`SELECT env_id, group_id, name, description, kind, config_json, networking_json,
		        active_build_id, latest_build_id, revision, metadata_json, archived_at, created_at, updated_at
		 FROM environments WHERE env_id = ? AND group_id = ?`,
		envID, groupID,
	)
	rec, err := scanEnvironmentRow(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, newValidationErr(404, contracts.ErrorTypeNotFound, fmt.Sprintf("No environment %s.", envID))
	}
	return rec, err
}

func (s *EnvironmentStore) List(ctx context.Context, groupID string, includeArchived bool, limit int) ([]EnvironmentRecord, error) {
	groupID = normGroup(groupID)
	if limit <= 0 || limit > 100 {
		limit = 20
	}
	q := `SELECT env_id, group_id, name, description, kind, config_json, networking_json,
	             active_build_id, latest_build_id, revision, metadata_json, archived_at, created_at, updated_at
	      FROM environments WHERE group_id = ?`
	if !includeArchived {
		q += ` AND archived_at IS NULL`
	}
	q += ` ORDER BY created_at DESC, env_id DESC LIMIT ?`
	rows, err := s.db.QueryContext(ctx, q, groupID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []EnvironmentRecord
	for rows.Next() {
		rec, err := scanEnvironmentRow(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *rec)
	}
	return out, rows.Err()
}

func (s *EnvironmentStore) Update(ctx context.Context, groupID, envID string, name, description *string, configJSON, networkingJSON, metadataJSON *contracts.RawJSON) (*EnvironmentRecord, error) {
	groupID = normGroup(groupID)
	cur, err := s.Get(ctx, groupID, envID)
	if err != nil {
		return nil, err
	}
	if cur.ArchivedAt != nil {
		return nil, &InvalidInputError{Message: fmt.Sprintf("Environment %s is archived.", envID)}
	}
	now, err := s.nowMs(ctx)
	if err != nil {
		return nil, err
	}
	newName := cur.Name
	if name != nil {
		newName = *name
	}
	newDesc := cur.Description
	if description != nil {
		newDesc = *description
	}
	newCfg := cur.ConfigJSON
	if configJSON != nil {
		newCfg = *configJSON
	}
	newKind := cur.Kind
	if len(newCfg) > 0 {
		var cfgMeta struct {
			Type string `json:"type"`
		}
		if json.Unmarshal(newCfg, &cfgMeta) == nil && cfgMeta.Type != "" {
			newKind = cfgMeta.Type
		}
	}
	newNet := cur.NetworkingJSON
	if networkingJSON != nil {
		newNet = *networkingJSON
	}
	newMeta := cur.MetadataJSON
	if metadataJSON != nil {
		newMeta = *metadataJSON
	}
	var outIDs []int64
	if err := withTx(ctx, s.db, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx,
			`UPDATE environments SET name = ?, description = ?, kind = ?, config_json = ?, networking_json = ?,
			        metadata_json = ?, revision = revision + 1, updated_at = ?
			 WHERE env_id = ? AND group_id = ?`,
			newName, newDesc, newKind, string(newCfg), string(newNet), string(newMeta), now, envID, groupID,
		); err != nil {
			return err
		}
		return enqueueAndCollectOutboxTx(ctx, tx, s.outbox, &outIDs, groupID, "environment.updated", "environment", envID, nil, now)
	}); err != nil {
		return nil, err
	}
	if s.outbox != nil && len(outIDs) > 0 {
		s.outbox.Notify(outIDs...)
	}
	return s.Get(ctx, groupID, envID)
}

func (s *EnvironmentStore) Archive(ctx context.Context, groupID, envID string) (*EnvironmentRecord, error) {
	groupID = normGroup(groupID)
	now, err := s.nowMs(ctx)
	if err != nil {
		return nil, err
	}
	var outIDs []int64
	if err := withTx(ctx, s.db, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx,
			`UPDATE environments SET archived_at = COALESCE(archived_at, ?), updated_at = ?
			 WHERE env_id = ? AND group_id = ?`,
			now, now, envID, groupID,
		)
		if err != nil {
			return err
		}
		n, _ := res.RowsAffected()
		if n == 0 {
			return newValidationErr(404, contracts.ErrorTypeNotFound, fmt.Sprintf("No environment %s.", envID))
		}
		return enqueueAndCollectOutboxTx(ctx, tx, s.outbox, &outIDs, groupID, "environment.archived", "environment", envID, nil, now)
	}); err != nil {
		return nil, err
	}
	if s.outbox != nil && len(outIDs) > 0 {
		s.outbox.Notify(outIDs...)
	}
	return s.Get(ctx, groupID, envID)
}

func (s *EnvironmentStore) Delete(ctx context.Context, groupID, envID string) error {
	groupID = normGroup(groupID)
	res, err := s.db.ExecContext(ctx,
		`DELETE FROM environments WHERE env_id = ? AND group_id = ?`,
		envID, groupID,
	)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return newValidationErr(404, contracts.ErrorTypeNotFound, fmt.Sprintf("No environment %s.", envID))
	}
	return nil
}

// TokenUsage is the token counts of one model request, as a harness reports them in the
// model_usage of span.model_request_end, or of many of them summed. input_tokens are the
// ones neither read from a cache nor written to it, and reasoning tokens are part of
// output_tokens, so the four counts add up to everything the model was paid for.
type TokenUsage struct {
	InputTokens              int64 `json:"input_tokens"`
	OutputTokens             int64 `json:"output_tokens"`
	CacheCreationInputTokens int64 `json:"cache_creation_input_tokens"`
	CacheReadInputTokens     int64 `json:"cache_read_input_tokens"`
}

func (u *TokenUsage) add(t TokenUsage) {
	u.InputTokens += t.InputTokens
	u.OutputTokens += t.OutputTokens
	u.CacheCreationInputTokens += t.CacheCreationInputTokens
	u.CacheReadInputTokens += t.CacheReadInputTokens
}

func (u *TokenUsage) sub(t TokenUsage) {
	u.InputTokens -= t.InputTokens
	u.OutputTokens -= t.OutputTokens
	u.CacheCreationInputTokens -= t.CacheCreationInputTokens
	u.CacheReadInputTokens -= t.CacheReadInputTokens
}

// SessionUsageSnapshot is the usage of a thread or of a session.
type SessionUsageSnapshot struct {
	TokenUsage
	WebSearchRequests int64 `json:"web_search_requests"`
	WebFetchRequests  int64 `json:"web_fetch_requests"`
	// NamedModels is the part of TokenUsage of the requests whose span names the model config
	// that served it, by alias. SessionCost.ByModel splits all of TokenUsage.
	NamedModels map[string]TokenUsage `json:"named_models,omitempty"`
}

func addModel(by *map[string]TokenUsage, alias string, t TokenUsage) {
	if alias == "" || t == (TokenUsage{}) {
		return
	}
	if *by == nil {
		*by = map[string]TokenUsage{}
	}
	m := (*by)[alias]
	m.add(t)
	(*by)[alias] = m
}

// SessionMetadataRecord mirrors session_metadata plus the main thread head snapshot.
type SessionMetadataRecord struct {
	SessionID               string
	GroupID                 string
	ParentSessionID         string
	PrincipalID             string
	AgentID                 string
	AgentVersion            int64
	HarnessID               string
	HarnessVersion          string
	HarnessDriverDigest     string
	HarnessWorkerSHA256     string
	EnvironmentID           string
	EnvironmentBuildID      string
	EnvironmentSnapshotJSON contracts.RawJSON
	ModelAlias              string
	Title                   string
	MetadataJSON            contracts.RawJSON
	AttributesJSON          contracts.RawJSON
	ResourcesJSON           contracts.RawJSON
	BudgetJSON              contracts.RawJSON
	VaultIDsJSON            contracts.RawJSON
	ArchivedAt              *int64
	DeletedAt               *int64
	VolumeDeletedAt         *int64
	CreatedAt               int64
	UpdatedAt               int64
	MainHead                contracts.ThreadHead
	ExternalStatus          string
	Usage                   SessionUsageSnapshot
}

// HarnessBinding is the harness build the session runs with.
func (r *SessionMetadataRecord) HarnessBinding() contracts.HarnessBinding {
	return contracts.HarnessBinding{ID: r.HarnessID, Version: r.HarnessVersion, DriverDigest: r.HarnessDriverDigest, WorkerSHA256: r.HarnessWorkerSHA256}
}

type CreateSessionInput struct {
	SessionID       string
	GroupID         string
	ParentSessionID string
	PrincipalID     string
	AgentRef        contracts.AgentRef
	EnvironmentID   string
	ModelAlias      string
	Title           string
	MetadataJSON    contracts.RawJSON
	ResourcesJSON   contracts.RawJSON
	BudgetJSON      contracts.RawJSON
	VaultIDs        []string
}

// SessionFileResource mirrors a resource (file or memory_store) attached to a session.
type SessionFileResource struct {
	ID               string            `json:"id"`
	Type             string            `json:"type"`
	FileID           string            `json:"file_id,omitempty"`
	MemoryStoreID    string            `json:"memory_store_id,omitempty"`
	Access           string            `json:"access,omitempty"`
	Name             string            `json:"name,omitempty"`
	Description      string            `json:"description,omitempty"`
	Instructions     string            `json:"instructions,omitempty"`
	URL              string            `json:"url,omitempty"`
	Checkout         contracts.RawJSON `json:"checkout,omitempty"`
	HasAuthorization bool              `json:"has_authorization,omitempty"`
	MountPath        string            `json:"mount_path"`
	CreatedAt        string            `json:"created_at"`
	UpdatedAt        string            `json:"updated_at"`
}

// SessionMetadataStore manages session_metadata, main thread initialization, archive/delete stop, and usage projection.
type SessionMetadataStore struct {
	db             *sql.DB
	events         *EventStore
	agents         *MySQLAgentRegistry
	envs           *EnvironmentStore
	files          *FileStore
	vaults         *VaultStore
	memory         *MemoryStore
	skills         *MySQLSkillRegistry
	outbox         *OutboxStore
	models         *ModelConfigStore
	masterKey      []byte
	doorbell       contracts.Doorbell
	clock          func() int64
	resolveHarness func(ref *contracts.HarnessRef) (contracts.HarnessDeclaration, error)
}

func NewSessionMetadataStore(db *sql.DB, events *EventStore, agents *MySQLAgentRegistry, envs *EnvironmentStore, doorbell contracts.Doorbell, clock func() int64) *SessionMetadataStore {
	return &SessionMetadataStore{db: db, events: events, agents: agents, envs: envs, doorbell: doorbell, clock: clock}
}

// SetHarnessResolver gives the store the harness build an agent's harness names, which a
// new session is bound to.
func (s *SessionMetadataStore) SetHarnessResolver(fn func(ref *contracts.HarnessRef) (contracts.HarnessDeclaration, error)) {
	s.resolveHarness = fn
}

func (s *SessionMetadataStore) SetFileStore(fs *FileStore)     { s.files = fs }
func (s *SessionMetadataStore) SetVaultStore(vs *VaultStore)   { s.vaults = vs }
func (s *SessionMetadataStore) SetMemoryStore(ms *MemoryStore)     { s.memory = ms }
func (s *SessionMetadataStore) SetSkillRegistry(sr *MySQLSkillRegistry) { s.skills = sr }
func (s *SessionMetadataStore) SetOutbox(o *OutboxStore)              { s.outbox = o }

// SetModelStore gives the store the models' prices, which a cost budget is counted in.
func (s *SessionMetadataStore) SetModelStore(m *ModelConfigStore) { s.models = m }

func dedupMemoryMountPath(slug string, used map[string]struct{}) string {
	base := contracts.SessionMemoryMountPrefix + slug
	if _, ok := used[base]; !ok {
		used[base] = struct{}{}
		return base
	}
	for i := 2; ; i++ {
		cand := fmt.Sprintf("%s-%d", base, i)
		if _, ok := used[cand]; !ok {
			used[cand] = struct{}{}
			return cand
		}
	}
}

func formatISOMs(ms int64) string {
	return time.UnixMilli(ms).UTC().Format("2006-01-02T15:04:05.000Z")
}

func (s *SessionMetadataStore) normalizeCreateSessionResources(ctx context.Context, groupID string, raw contracts.RawJSON, now int64) (contracts.RawJSON, []pendingGitRepoSecret, error) {
	if len(raw) == 0 || strings.TrimSpace(string(raw)) == "" || strings.TrimSpace(string(raw)) == "null" {
		return contracts.RawJSON(`[]`), nil, nil
	}
	var items []map[string]any
	if err := json.Unmarshal(raw, &items); err != nil {
		return nil, nil, &InvalidInputError{Message: "resources must be a JSON array"}
	}
	if len(items) == 0 {
		return contracts.RawJSON(`[]`), nil, nil
	}
	ts := formatISOMs(now)
	out := make([]SessionFileResource, 0, len(items))
	var secrets []pendingGitRepoSecret
	seenPaths := make(map[string]struct{}, len(items))
	seenMemStores := make(map[string]struct{})
	for idx, item := range items {
		rType, _ := item["type"].(string)
		switch rType {
		case "file":
			fileID, _ := item["file_id"].(string)
			fileID = strings.TrimSpace(fileID)
			if fileID == "" {
				return nil, nil, &InvalidInputError{Message: "file resource requires file_id"}
			}
			mp := ""
			if rawMP, ok := item["mount_path"].(string); ok {
				cleaned, err := contracts.ValidateSessionFileMountPath(rawMP)
				if err != nil {
					return nil, nil, err
				}
				mp = cleaned
			}
			if mp == "" {
				mp = contracts.SessionFileUploadPrefix + fileID
			}
			for prev := range seenPaths {
				if mp == prev || strings.HasPrefix(mp, prev+"/") || strings.HasPrefix(prev, mp+"/") {
					return nil, nil, &InvalidInputError{Message: fmt.Sprintf("conflicting mount_path %q vs %q", mp, prev)}
				}
			}
			seenPaths[mp] = struct{}{}
			if s.files != nil {
				fRec, err := s.files.GetFile(ctx, groupID, fileID)
				if err != nil {
					if errors.As(err, new(*ResourceNotFoundError)) {
						return nil, nil, &InvalidInputError{Message: fmt.Sprintf("file %q not found", fileID)}
					}
					return nil, nil, err
				}
				if fRec.ExpiresAt != nil && *fRec.ExpiresAt <= now {
					return nil, nil, &InvalidInputError{Message: fmt.Sprintf("file %q has expired", fileID)}
				}
			}
			out = append(out, SessionFileResource{
				ID:        newRandomID("sesrsc"),
				Type:      "file",
				FileID:    fileID,
				MountPath: mp,
				CreatedAt: ts,
				UpdatedAt: ts,
			})
		case "memory_store":
			storeID, _ := item["memory_store_id"].(string)
			storeID = strings.TrimSpace(storeID)
			if storeID == "" {
				return nil, nil, &InvalidInputError{Message: "memory_store resource requires memory_store_id"}
			}
			if _, dup := seenMemStores[storeID]; dup {
				return nil, nil, &InvalidInputError{Message: fmt.Sprintf("duplicate memory_store_id %q", storeID)}
			}
			seenMemStores[storeID] = struct{}{}
			access, _ := item["access"].(string)
			access = strings.TrimSpace(access)
			if access == "" {
				access = "read_write"
			} else if access != "read_write" && access != "read_only" {
				return nil, nil, &InvalidInputError{Message: "memory_store access must be read_write or read_only"}
			}
			instr, _ := item["instructions"].(string)
			if len(instr) > 4096 {
				return nil, nil, &InvalidInputError{Message: "memory_store instructions exceed maximum length of 4096"}
			}
			stName := storeID
			stDesc := ""
			if s.memory != nil {
				st, err := s.memory.GetStore(ctx, groupID, storeID)
				if err != nil {
					if errors.As(err, new(*ResourceNotFoundError)) {
						return nil, nil, &InvalidInputError{Message: fmt.Sprintf("memory store %q not found", storeID)}
					}
					return nil, nil, err
				}
				if st.ArchivedAt != nil {
					return nil, nil, &InvalidInputError{Message: fmt.Sprintf("memory store %q is archived", storeID)}
				}
				stName = st.Name
				stDesc = st.Description
			}
			mp := dedupMemoryMountPath(contracts.SlugifyMemoryStoreName(stName), seenPaths)
			out = append(out, SessionFileResource{
				ID:            newRandomID("sesrsc"),
				Type:          "memory_store",
				MemoryStoreID: storeID,
				Access:        access,
				Name:          stName,
				Description:   stDesc,
				Instructions:  instr,
				MountPath:     mp,
				CreatedAt:     ts,
				UpdatedAt:     ts,
			})
		case "github_repository":
			resItem, tok, verr := buildNormalizedGitRepoResource(idx, item, seenPaths, ts)
			if verr != nil {
				return nil, nil, verr
			}
			if strings.TrimSpace(tok) != "" {
				secrets = append(secrets, pendingGitRepoSecret{ResourceID: resItem.ID, Token: tok})
			}
			out = append(out, resItem)
		default:
			return nil, nil, &InvalidInputError{Message: fmt.Sprintf("session resource type %q is not supported", rType)}
		}
	}
	b, err := json.Marshal(out)
	if err != nil {
		return nil, nil, err
	}
	return contracts.RawJSON(b), secrets, nil
}

func (s *SessionMetadataStore) nowMs(ctx context.Context) (int64, error) {
	if s.clock != nil {
		return s.clock(), nil
	}
	return queryDBNowMs(ctx, s.db)
}

// HarnessNeeds gives the capabilities an agent needs a harness to have: its own, and
// those of the agents its multiagent block hands work to.
func (r *MySQLAgentRegistry) HarnessNeeds(ctx context.Context, groupID string, agent contracts.RawJSON) ([]string, error) {
	needs := contracts.AgentNeeds(agent)
	refs, _, _ := extractPredefinedRefsFromRaw(agent)
	for _, ref := range refs {
		rm, ok := ref.(map[string]any)
		if !ok || rm["type"] != "agent" {
			continue
		}
		id, _ := rm["id"].(string)
		var ver *int64
		if v, ok := safePositiveInt(rm["version"]); ok {
			ver = &v
		}
		sub, err := r.GetAgent(ctx, groupID, contracts.AgentRef{ID: id, Version: ver})
		if err != nil {
			return nil, err
		}
		for _, c := range contracts.AgentNeeds(sub) {
			if !slices.Contains(needs, c) {
				needs = append(needs, c)
			}
		}
	}
	slices.Sort(needs)
	return needs, nil
}

// HarnessLacks refuses a harness build that lacks what an agent needs, naming the build
// and the capabilities.
func HarnessLacks(build contracts.HarnessDeclaration, agentName string, needs []string) error {
	if missing := build.Missing(needs); len(missing) > 0 {
		return &InvalidInputError{Message: fmt.Sprintf("the harness %s@%s lacks %s, which the agent %q needs", build.ID, build.Version, strings.Join(missing, ", "), agentName)}
	}
	return nil
}

// checkHarnessFits refuses a new session whose harness build lacks what its agent needs,
// or does not speak its model's protocol.
func (s *SessionMetadataStore) checkHarnessFits(ctx context.Context, groupID string, build contracts.HarnessDeclaration, agent contracts.RawJSON, modelAlias string) error {
	needs, err := s.agents.HarnessNeeds(ctx, groupID, agent)
	if err != nil {
		return err
	}
	var named struct {
		Name string `json:"name"`
	}
	_ = json.Unmarshal(agent, &named)
	if err := HarnessLacks(build, named.Name, needs); err != nil {
		return err
	}
	if modelAlias == "" {
		modelAlias = agentModelID(agent)
	}
	if s.models == nil {
		return nil
	}
	for _, alias := range []string{modelAlias, agentFallbackModelID(agent)} {
		if alias == "" {
			continue
		}
		m, err := s.models.Get(ctx, groupID, alias)
		if IsNotFound(err) {
			continue
		}
		if err != nil {
			return err
		}
		if !slices.Contains(build.SupportedProtocols, contracts.ModelProtocol(m.ProviderType)) {
			return &InvalidInputError{Message: fmt.Sprintf("the harness %s@%s does not speak %s, the protocol of the model %q", build.ID, build.Version, m.ProviderType, alias)}
		}
	}
	return nil
}

func (s *SessionMetadataStore) CreateSession(ctx context.Context, in CreateSessionInput) (*SessionMetadataRecord, error) {
	groupID := normGroup(in.GroupID)
	sessionID := in.SessionID
	if sessionID == "" {
		sessionID = newRandomID("sess")
	}

	agentRaw, err := s.agents.GetAgent(ctx, groupID, in.AgentRef)
	if err != nil {
		return nil, err
	}
	if len(agentRaw) == 0 {
		return nil, &AgentNotFoundError{Ref: in.AgentRef}
	}
	summary, err := ValidateAgentSnapshot(agentRaw)
	if err != nil {
		return nil, err
	}
	if s.resolveHarness == nil {
		return nil, &InvalidInputError{Message: "no harness is installed"}
	}
	build, err := s.resolveHarness(&contracts.HarnessRef{ID: summary.HarnessID, Version: summary.HarnessVersion})
	if err != nil {
		return nil, &InvalidInputError{Message: err.Error()}
	}
	if err := s.checkHarnessFits(ctx, groupID, build, agentRaw, in.ModelAlias); err != nil {
		return nil, err
	}

	env, err := s.envs.Get(ctx, groupID, in.EnvironmentID)
	if err != nil {
		return nil, err
	}
	if env.ArchivedAt != nil {
		return nil, &InvalidInputError{Message: fmt.Sprintf("Environment %s is archived.", env.EnvID)}
	}
	if agentUsesMCPServers(agentRaw) && !IsMCPAllowedByNetworking(env.NetworkingJSON) {
		return nil, &InvalidInputError{Message: "environment networking disallows MCP servers (set networking.allow_mcp_servers=true or type='unrestricted')"}
	}
	// The session keeps one build for life. That is the active one, except that a session
	// created while a build runs waits for that build, and an environment whose software
	// has never built gives its failed build, so the session hears why instead of running
	// without the software.
	buildID := env.ActiveBuildID
	if env.LatestBuildID != "" && env.LatestBuildID != buildID {
		var status string
		if err := s.db.QueryRowContext(ctx,
			`SELECT status FROM environment_builds WHERE build_id = ? AND group_id = ?`, env.LatestBuildID, groupID,
		).Scan(&status); err == nil && (buildID == "" || status == BuildStatusWaiting || status == BuildStatusBuilding) {
			buildID = env.LatestBuildID
		}
	}
	envSnap, _ := json.Marshal(map[string]any{
		"env_id":     env.EnvID,
		"kind":       env.Kind,
		"config":     env.ConfigJSON,
		"networking": env.NetworkingJSON,
	})

	metaJSON := in.MetadataJSON
	if len(metaJSON) == 0 {
		metaJSON = contracts.RawJSON(`{}`)
	}
	parentSessionID := strings.TrimSpace(in.ParentSessionID)
	if parentSessionID != "" {
		if parentSessionID == sessionID {
			return nil, &InvalidInputError{Message: "parent_session_id cannot reference the session itself"}
		}
		var parentExists int
		perr := s.db.QueryRowContext(ctx,
			`SELECT 1 FROM session_metadata WHERE session_id = ? AND group_id = ? AND deleted_at IS NULL`,
			parentSessionID, groupID,
		).Scan(&parentExists)
		if errors.Is(perr, sql.ErrNoRows) {
			return nil, &ResourceNotFoundError{Kind: "session", ID: parentSessionID}
		}
		if perr != nil {
			return nil, perr
		}
	}
	var budgetVal any = nil
	budgetArmed := 1
	if len(in.BudgetJSON) > 0 && strings.TrimSpace(string(in.BudgetJSON)) != "" && strings.TrimSpace(string(in.BudgetJSON)) != "null" {
		if bErr := contracts.ValidateSessionBudgetJSON(in.BudgetJSON); bErr != nil {
			return nil, &InvalidInputError{Message: bErr.Error()}
		}
		var cfg BudgetLimitConfig
		_ = json.Unmarshal(in.BudgetJSON, &cfg)
		if cfg.MaxListCost != nil {
			model := in.ModelAlias
			if model == "" {
				model = agentModelID(agentRaw)
			}
			if m := s.unpricedModel(ctx, s.db, groupID, model, agentRaw); m != "" {
				return nil, noPrice(m)
			}
		}
		budgetVal = string(in.BudgetJSON)
		budgetArmed = 1
	}

	preNow, err := s.nowMs(ctx)
	if err != nil {
		return nil, err
	}
	resJSON, pendingRepoSecrets, err := s.normalizeCreateSessionResources(ctx, groupID, in.ResourcesJSON, preNow)
	if err != nil {
		return nil, err
	}
	cleanVaultIDs, err := s.sessionVaults(ctx, groupID, agentRaw, summary, in.VaultIDs)
	if err != nil {
		return nil, err
	}
	if cleanVaultIDs == nil {
		cleanVaultIDs = []string{}
	}
	vaultIDsBytes, err := json.Marshal(cleanVaultIDs)
	if err != nil {
		return nil, err
	}

	err = s.events.WithLockedTx(ctx, func(tx *sql.Tx, _ func(contracts.ThreadRef) (*EventTx, error)) error {
		now, err := s.nowMs(ctx)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO session_metadata
			 (session_id, group_id, parent_session_id, principal_id, agent_id, agent_version, harness_id, harness_version,
			  harness_driver_digest, harness_worker_sha256,
			  environment_id, environment_build_id, environment_snapshot_json, model_alias, title,
			  metadata_json, resources_json, budget_json, budget_webhook_armed, vault_ids_json, created_at, updated_at)
			 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			sessionID, groupID, parentSessionID, in.PrincipalID, summary.ID, summary.Version, build.ID, build.Version,
			build.DriverDigest, build.WorkerArtifactSHA256,
			env.EnvID, buildID, string(envSnap), in.ModelAlias, in.Title,
			string(metaJSON), string(resJSON), budgetVal, budgetArmed, string(vaultIDsBytes), now, now,
		); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO session_agents (session_id, group_id, agent_id, version) VALUES (?, ?, ?, ?)`,
			sessionID, groupID, summary.ID, summary.Version,
		); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO sessions (session_id, thread_id, status, external_status, updated_at)
			 VALUES (?, ?, 'idle', 'idle', ?)`,
			sessionID, contracts.MainThreadID, now,
		); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO run_leases (session_id, thread_id) VALUES (?, ?)`,
			sessionID, contracts.MainThreadID,
		); err != nil {
			return err
		}
		mk := s.effectiveMasterKey()
		for _, ps := range pendingRepoSecrets {
			if err := insertGitRepoSecretTx(ctx, tx, mk, groupID, sessionID, ps.ResourceID, ps.Token, now); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return s.GetSession(ctx, groupID, sessionID)
}

func scanSessionMetadataRow(scanner interface{ Scan(...any) error }) (*SessionMetadataRecord, error) {
	var rec SessionMetadataRecord
	var envSnap, meta, attr, res, budget, vaultIDs, usageStr sql.NullString
	var arch, del, volDel sql.NullInt64
	var wakeAt sql.NullInt64
	err := scanner.Scan(
		&rec.SessionID, &rec.GroupID, &rec.ParentSessionID, &rec.PrincipalID,
		&rec.AgentID, &rec.AgentVersion, &rec.HarnessID, &rec.HarnessVersion,
		&rec.HarnessDriverDigest, &rec.HarnessWorkerSHA256,
		&rec.EnvironmentID, &rec.EnvironmentBuildID, &envSnap, &rec.ModelAlias, &rec.Title,
		&meta, &attr, &res, &budget, &vaultIDs, &arch, &del, &volDel, &rec.CreatedAt, &rec.UpdatedAt,
		&rec.MainHead.LastSeq, &rec.MainHead.LastCreatedAt, &rec.MainHead.ContextSeq,
		&rec.MainHead.BaseSeq, &rec.MainHead.SettledSeq, &rec.MainHead.Status,
		&rec.ExternalStatus, &wakeAt, &rec.MainHead.SandboxPending, &usageStr,
	)
	if err != nil {
		return nil, err
	}
	rec.MainHead.SessionID = rec.SessionID
	rec.MainHead.ThreadID = contracts.MainThreadID
	if wakeAt.Valid {
		v := wakeAt.Int64
		rec.MainHead.WakeAt = &v
	}
	if arch.Valid {
		v := arch.Int64
		rec.ArchivedAt = &v
	}
	if del.Valid {
		v := del.Int64
		rec.DeletedAt = &v
	}
	if volDel.Valid {
		v := volDel.Int64
		rec.VolumeDeletedAt = &v
	}
	if envSnap.Valid {
		rec.EnvironmentSnapshotJSON = contracts.RawJSON(envSnap.String)
	}
	if meta.Valid {
		rec.MetadataJSON = contracts.RawJSON(meta.String)
	} else {
		rec.MetadataJSON = contracts.RawJSON(`{}`)
	}
	if attr.Valid {
		rec.AttributesJSON = contracts.RawJSON(attr.String)
	}
	if res.Valid {
		rec.ResourcesJSON = contracts.RawJSON(res.String)
	} else {
		rec.ResourcesJSON = contracts.RawJSON(`[]`)
	}
	if budget.Valid {
		rec.BudgetJSON = contracts.RawJSON(budget.String)
	}
	if vaultIDs.Valid && strings.TrimSpace(vaultIDs.String) != "" {
		rec.VaultIDsJSON = contracts.RawJSON(vaultIDs.String)
	} else {
		rec.VaultIDsJSON = contracts.RawJSON(`[]`)
	}
	if usageStr.Valid && usageStr.String != "" {
		_ = json.Unmarshal([]byte(usageStr.String), &rec.Usage)
	}
	return &rec, nil
}

const sessionSelectCols = `
	sm.session_id, sm.group_id, sm.parent_session_id, sm.principal_id,
	sm.agent_id, sm.agent_version, sm.harness_id, sm.harness_version,
	sm.harness_driver_digest, sm.harness_worker_sha256,
	sm.environment_id, sm.environment_build_id, sm.environment_snapshot_json, sm.model_alias, sm.title,
	sm.metadata_json, sm.attributes_json, sm.resources_json, sm.budget_json, sm.vault_ids_json,
	sm.archived_at, sm.deleted_at, sm.volume_deleted_at, sm.created_at, sm.updated_at,
	s.last_seq, s.last_created_at, s.context_seq, s.base_seq, s.settled_seq,
	s.status, s.external_status, s.wake_at, s.sandbox_pending, s.usage_snapshot_json`

func (s *SessionMetadataStore) GetSession(ctx context.Context, groupID, sessionID string) (*SessionMetadataRecord, error) {
	groupID = normGroup(groupID)
	row := s.db.QueryRowContext(ctx,
		`SELECT `+sessionSelectCols+`
		 FROM session_metadata sm
		 JOIN sessions s ON s.session_id = sm.session_id AND s.thread_id = ?
		 WHERE sm.session_id = ? AND sm.group_id = ? AND sm.deleted_at IS NULL`,
		contracts.MainThreadID, sessionID, groupID,
	)
	rec, err := scanSessionMetadataRow(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, &ThreadNotFoundError{Ref: contracts.ThreadRef{SessionID: sessionID, ThreadID: contracts.MainThreadID}}
	}
	if err != nil {
		return nil, err
	}
	if usage, uerr := s.AggregateSessionUsage(ctx, sessionID); uerr == nil {
		rec.Usage = usage
	}
	return rec, nil
}

func (s *SessionMetadataStore) ListSessions(ctx context.Context, groupID string, includeArchived bool, limit int) ([]SessionMetadataRecord, error) {
	return s.ListSessionsFiltered(ctx, groupID, includeArchived, "", limit)
}

func (s *SessionMetadataStore) ListSessionsFiltered(ctx context.Context, groupID string, includeArchived bool, memoryStoreID string, limit int) ([]SessionMetadataRecord, error) {
	return s.ListSessionsWithFilters(ctx, groupID, includeArchived, memoryStoreID, "", limit)
}

func (s *SessionMetadataStore) ListSessionsWithFilters(ctx context.Context, groupID string, includeArchived bool, memoryStoreID, parentSessionID string, limit int) ([]SessionMetadataRecord, error) {
	groupID = normGroup(groupID)
	if limit <= 0 {
		limit = 20
	} else if limit > 100 {
		limit = 100
	}
	q := `SELECT ` + sessionSelectCols + `
	      FROM session_metadata sm
	      JOIN sessions s ON s.session_id = sm.session_id AND s.thread_id = ?
	      WHERE sm.group_id = ? AND sm.deleted_at IS NULL`
	args := []any{contracts.MainThreadID, groupID}
	if !includeArchived {
		q += ` AND sm.archived_at IS NULL`
	}
	if msID := strings.TrimSpace(memoryStoreID); msID != "" {
		needle, _ := json.Marshal(map[string]string{"type": "memory_store", "memory_store_id": msID})
		q += ` AND JSON_CONTAINS(sm.resources_json, ?, '$')`
		args = append(args, string(needle))
	}
	if psID := strings.TrimSpace(parentSessionID); psID != "" {
		q += ` AND sm.parent_session_id = ?`
		args = append(args, psID)
	}
	q += ` ORDER BY sm.created_at DESC, sm.session_id DESC LIMIT ?`
	args = append(args, limit)
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []SessionMetadataRecord
	for rows.Next() {
		rec, err := scanSessionMetadataRow(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *rec)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for i := range out {
		if agg, aggErr := s.AggregateSessionUsage(ctx, out[i].SessionID); aggErr == nil {
			out[i].Usage = agg
		}
	}
	return out, nil
}

func (s *SessionMetadataStore) UpdateSession(ctx context.Context, groupID, sessionID string, title *string, metadataJSON *contracts.RawJSON) (*SessionMetadataRecord, error) {
	return s.UpdateSessionWithBudget(ctx, groupID, sessionID, title, metadataJSON, false, nil, nil)
}

func (s *SessionMetadataStore) UpdateSessionWithBudget(
	ctx context.Context,
	groupID, sessionID string,
	title *string,
	metadataJSON *contracts.RawJSON,
	budgetSet bool,
	budgetJSON contracts.RawJSON,
	segStore *UsageSegmentStore,
) (*SessionMetadataRecord, error) {
	groupID = normGroup(groupID)
	if budgetSet {
		trimmedNew := strings.TrimSpace(string(budgetJSON))
		if trimmedNew != "" && trimmedNew != "null" {
			if bErr := contracts.ValidateSessionBudgetJSON(budgetJSON); bErr != nil {
				return nil, &InvalidInputError{Message: bErr.Error()}
			}
		}
	}
	err := s.events.WithLockedTx(ctx, func(tx *sql.Tx, _ func(contracts.ThreadRef) (*EventTx, error)) error {
		var curTitle, modelAlias, agentID string
		var agentVersion int64
		var curArmed int
		var curMeta, curBudget sql.NullString
		var archAt, delAt sql.NullInt64
		rowErr := tx.QueryRowContext(ctx,
			`SELECT title, metadata_json, budget_json, model_alias, agent_id, agent_version, budget_webhook_armed, archived_at, deleted_at
			 FROM session_metadata WHERE session_id = ? AND group_id = ? FOR UPDATE`,
			sessionID, groupID,
		).Scan(&curTitle, &curMeta, &curBudget, &modelAlias, &agentID, &agentVersion, &curArmed, &archAt, &delAt)
		if errors.Is(rowErr, sql.ErrNoRows) || (rowErr == nil && delAt.Valid) {
			return &ThreadNotFoundError{Ref: contracts.ThreadRef{SessionID: sessionID, ThreadID: contracts.MainThreadID}}
		}
		if rowErr != nil {
			return rowErr
		}
		if archAt.Valid {
			return &InvalidInputError{Message: fmt.Sprintf("Session %s is archived.", sessionID)}
		}
		now, err := queryDBNowMs(ctx, tx)
		if err != nil {
			return err
		}
		newTitle := curTitle
		if title != nil {
			newTitle = *title
		}
		newMeta := curMeta.String
		if newMeta == "" {
			newMeta = "{}"
		}
		if metadataJSON != nil {
			newMeta = string(*metadataJSON)
		}

		var updateBudgetCol bool
		var newBudgetVal any
		var newArmed int
		if budgetSet {
			trimmedNew := strings.TrimSpace(string(budgetJSON))
			trimmedCur := strings.TrimSpace(curBudget.String)
			hadBudget := curBudget.Valid && trimmedCur != "" && trimmedCur != "null"
			isRemoving := trimmedNew == "" || trimmedNew == "null"
			if !hadBudget {
				if !isRemoving {
					return &BudgetLimitRejectError{
						Reason:  "budget_create_only",
						Message: "A budget cannot be added to a session created without one (reason: budget_create_only).",
					}
				}
			} else {
				updateBudgetCol = true
				if isRemoving {
					newBudgetVal = nil
					newArmed = 0
				} else {
					var newCfg BudgetLimitConfig
					if uErr := json.Unmarshal(budgetJSON, &newCfg); uErr != nil {
						return &InvalidInputError{Message: fmt.Sprintf("invalid budget payload: %v", uErr)}
					}
					_ = segStore
					eval, evErr := evaluateSessionBudgetTx(ctx, tx, s, groupID, sessionID, modelAlias, agentID, agentVersion, contracts.RawJSON(curBudget.String), curArmed != 0, now)
					if evErr != nil {
						return evErr
					}
					if newCfg.MaxListCost != nil {
						if eval.ConsumedListCostUSD == nil {
							return noPrice(eval.Model)
						}
						model, agentRaw := s.sessionModelAndAgent(ctx, tx, groupID, modelAlias, agentID, agentVersion)
						if m := s.unpricedModel(ctx, tx, groupID, model, agentRaw); m != "" {
							return noPrice(m)
						}
						if amt, ok := parseBudgetAmountFloat(newCfg.MaxListCost.Amount); ok && amt <= *eval.ConsumedListCostUSD {
							return &BudgetLimitRejectError{
								Reason:  "budget_not_raised",
								Message: fmt.Sprintf("budget.max_list_cost (%v) must exceed consumed list cost (%.6f) (reason: budget_not_raised)", amt, *eval.ConsumedListCostUSD),
							}
						}
					}
					if newCfg.MaxActiveSeconds != nil && *newCfg.MaxActiveSeconds <= eval.ConsumedActiveSeconds {
						return &BudgetLimitRejectError{
							Reason:  "budget_not_raised",
							Message: fmt.Sprintf("budget.max_active_seconds (%v) must exceed consumed active seconds (%.3f) (reason: budget_not_raised)", *newCfg.MaxActiveSeconds, eval.ConsumedActiveSeconds),
						}
					}
					if newCfg.MaxTokens != nil && *newCfg.MaxTokens <= eval.ConsumedTokens {
						return &BudgetLimitRejectError{
							Reason:  "budget_not_raised",
							Message: fmt.Sprintf("budget.max_tokens (%d) must exceed consumed tokens (%d) (reason: budget_not_raised)", *newCfg.MaxTokens, eval.ConsumedTokens),
						}
					}
					newBudgetVal = string(budgetJSON)
					newArmed = 1
				}
			}
		}

		if updateBudgetCol {
			if _, err := tx.ExecContext(ctx,
				`UPDATE session_metadata SET title = ?, metadata_json = ?, budget_json = ?, budget_webhook_armed = ?, updated_at = ?
				 WHERE session_id = ? AND group_id = ? AND deleted_at IS NULL`,
				newTitle, newMeta, newBudgetVal, newArmed, now, sessionID, groupID,
			); err != nil {
				return err
			}
		} else {
			if _, err := tx.ExecContext(ctx,
				`UPDATE session_metadata SET title = ?, metadata_json = ?, updated_at = ?
				 WHERE session_id = ? AND group_id = ? AND deleted_at IS NULL`,
				newTitle, newMeta, now, sessionID, groupID,
			); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return s.GetSession(ctx, groupID, sessionID)
}

func decodeSessionFileResources(raw contracts.RawJSON) []SessionFileResource {
	var list []SessionFileResource
	_ = json.Unmarshal(raw, &list)
	if list == nil {
		return []SessionFileResource{}
	}
	return list
}

func (s *SessionMetadataStore) ListSessionResources(ctx context.Context, groupID, sessionID string) ([]SessionFileResource, error) {
	rec, err := s.GetSession(ctx, groupID, sessionID)
	if err != nil {
		return nil, err
	}
	return decodeSessionFileResources(rec.ResourcesJSON), nil
}

func sessionResourceMatchesID(item SessionFileResource, resourceID string) bool {
	return item.ID == resourceID || (item.Type == "memory_store" && item.MemoryStoreID == resourceID)
}

func (s *SessionMetadataStore) GetSessionResource(ctx context.Context, groupID, sessionID, resourceID string) (*SessionFileResource, error) {
	list, err := s.ListSessionResources(ctx, groupID, sessionID)
	if err != nil {
		return nil, err
	}
	for i := range list {
		if sessionResourceMatchesID(list[i], resourceID) {
			return &list[i], nil
		}
	}
	return nil, &ResourceNotFoundError{Kind: "session_resource", ID: resourceID}
}

func (s *SessionMetadataStore) FindOrAttachSessionFile(ctx context.Context, groupID, sessionID, mountPath, mimeType string, data []byte) (*SessionFileResource, error) {
	cleaned, err := contracts.ValidateSessionFileMountPath(mountPath)
	if err != nil {
		return nil, err
	}
	if cleaned == "" {
		return nil, &InvalidInputError{Message: "mount_path is required"}
	}
	if s.files == nil {
		return nil, &InvalidInputError{Message: "file storage is unavailable"}
	}
	attached := func() (*SessionFileResource, error) {
		list, err := s.ListSessionResources(ctx, groupID, sessionID)
		if err != nil {
			return nil, err
		}
		for i := range list {
			if list[i].Type == "file" && list[i].MountPath == cleaned {
				return &list[i], nil
			}
		}
		return nil, nil
	}
	if res, err := attached(); err != nil || res != nil {
		return res, err
	}
	rec, err := s.files.UploadFile(ctx, groupID, cleaned[strings.LastIndex(cleaned, "/")+1:], mimeType, "session", sessionID, nil, data)
	if err != nil {
		return nil, err
	}
	res, err := s.AddSessionResource(ctx, groupID, sessionID, rec.FileID, cleaned)
	if err != nil {
		_ = s.files.DeleteFile(ctx, groupID, rec.FileID)
		if errors.As(err, new(*ConflictError)) {
			if res, lerr := attached(); lerr == nil && res != nil {
				return res, nil
			}
		}
		return nil, err
	}
	return res, nil
}

func (s *SessionMetadataStore) AddSessionResource(ctx context.Context, groupID, sessionID, fileID, mountPath string) (*SessionFileResource, error) {
	groupID = normGroup(groupID)
	fileID = strings.TrimSpace(fileID)
	if fileID == "" {
		return nil, &InvalidInputError{Message: "file_id is required"}
	}
	cleanedMP, err := contracts.ValidateSessionFileMountPath(mountPath)
	if err != nil {
		return nil, err
	}
	if cleanedMP == "" {
		cleanedMP = contracts.SessionFileUploadPrefix + fileID
	}
	var created SessionFileResource
	err = s.events.WithLockedTx(ctx, func(tx *sql.Tx, _ func(contracts.ThreadRef) (*EventTx, error)) error {
		now, err := s.nowMs(ctx)
		if err != nil {
			return err
		}
		var resStr sql.NullString
		var arch, del sql.NullInt64
		err = tx.QueryRowContext(ctx,
			`SELECT resources_json, archived_at, deleted_at FROM session_metadata WHERE session_id = ? AND group_id = ? FOR UPDATE`,
			sessionID, groupID,
		).Scan(&resStr, &arch, &del)
		if errors.Is(err, sql.ErrNoRows) || (err == nil && del.Valid) {
			return &ThreadNotFoundError{Ref: contracts.ThreadRef{SessionID: sessionID, ThreadID: contracts.MainThreadID}}
		}
		if err != nil {
			return err
		}
		if arch.Valid {
			return &InvalidInputError{Message: fmt.Sprintf("Session %s is archived.", sessionID)}
		}
		if s.files != nil {
			fRec, ferr := s.files.GetFile(ctx, groupID, fileID)
			if ferr != nil {
				if errors.As(ferr, new(*ResourceNotFoundError)) {
					return &InvalidInputError{Message: fmt.Sprintf("file %q not found", fileID)}
				}
				return ferr
			}
			if fRec.ExpiresAt != nil && *fRec.ExpiresAt <= now {
				return &InvalidInputError{Message: fmt.Sprintf("file %q has expired", fileID)}
			}
		}
		list := decodeSessionFileResources(contracts.RawJSON(resStr.String))
		for _, item := range list {
			if item.MountPath == cleanedMP || strings.HasPrefix(cleanedMP, item.MountPath+"/") || strings.HasPrefix(item.MountPath, cleanedMP+"/") {
				return &ConflictError{Message: fmt.Sprintf("mount_path %q conflicts with %q attached to session", cleanedMP, item.MountPath)}
			}
		}
		ts := formatISOMs(now)
		created = SessionFileResource{
			ID:        newRandomID("sesrsc"),
			Type:      "file",
			FileID:    fileID,
			MountPath: cleanedMP,
			CreatedAt: ts,
			UpdatedAt: ts,
		}
		list = append(list, created)
		b, err := json.Marshal(list)
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx,
			`UPDATE session_metadata SET resources_json = ?, updated_at = ? WHERE session_id = ? AND group_id = ?`,
			string(b), now, sessionID, groupID,
		)
		return err
	})
	if err != nil {
		return nil, err
	}
	return &created, nil
}

func (s *SessionMetadataStore) DeleteSessionResource(ctx context.Context, groupID, sessionID, resourceID string) error {
	groupID = normGroup(groupID)
	return s.events.WithLockedTx(ctx, func(tx *sql.Tx, _ func(contracts.ThreadRef) (*EventTx, error)) error {
		now, err := s.nowMs(ctx)
		if err != nil {
			return err
		}
		var resStr sql.NullString
		var arch, del sql.NullInt64
		err = tx.QueryRowContext(ctx,
			`SELECT resources_json, archived_at, deleted_at FROM session_metadata WHERE session_id = ? AND group_id = ? FOR UPDATE`,
			sessionID, groupID,
		).Scan(&resStr, &arch, &del)
		if errors.Is(err, sql.ErrNoRows) || (err == nil && del.Valid) {
			return &ThreadNotFoundError{Ref: contracts.ThreadRef{SessionID: sessionID, ThreadID: contracts.MainThreadID}}
		}
		if err != nil {
			return err
		}
		if arch.Valid {
			return &InvalidInputError{Message: fmt.Sprintf("Session %s is archived.", sessionID)}
		}
		list := decodeSessionFileResources(contracts.RawJSON(resStr.String))
		found := false
		removedID := resourceID
		out := make([]SessionFileResource, 0, len(list))
		for _, item := range list {
			if sessionResourceMatchesID(item, resourceID) {
				found = true
				if item.ID != "" {
					removedID = item.ID
				}
				continue
			}
			out = append(out, item)
		}
		if !found {
			return &ResourceNotFoundError{Kind: "session_resource", ID: resourceID}
		}
		b, err := json.Marshal(out)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx,
			`UPDATE session_metadata SET resources_json = ?, updated_at = ? WHERE session_id = ? AND group_id = ?`,
			string(b), now, sessionID, groupID,
		); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx,
			`DELETE FROM session_resource_secrets WHERE session_id = ? AND group_id = ? AND (resource_id = ? OR resource_id = ?)`,
			sessionID, groupID, resourceID, removedID,
		)
		return err
	})
}

// AddSessionMemoryResource attaches a memory store to an active session.
func (s *SessionMetadataStore) AddSessionMemoryResource(ctx context.Context, groupID, sessionID, storeID, access, instructions string) (*SessionFileResource, error) {
	groupID = normGroup(groupID)
	storeID = strings.TrimSpace(storeID)
	if storeID == "" {
		return nil, &InvalidInputError{Message: "memory_store_id is required"}
	}
	access = strings.TrimSpace(access)
	if access == "" {
		access = "read_write"
	} else if access != "read_write" && access != "read_only" {
		return nil, &InvalidInputError{Message: "access must be read_write or read_only"}
	}
	if len(instructions) > 4096 {
		return nil, &InvalidInputError{Message: "instructions exceed maximum length of 4096"}
	}
	stName := storeID
	stDesc := ""
	if s.memory != nil {
		st, err := s.memory.GetStore(ctx, groupID, storeID)
		if err != nil {
			if errors.As(err, new(*ResourceNotFoundError)) {
				return nil, &InvalidInputError{Message: fmt.Sprintf("memory store %q not found", storeID)}
			}
			return nil, err
		}
		if st.ArchivedAt != nil {
			return nil, &InvalidInputError{Message: fmt.Sprintf("memory store %q is archived", storeID)}
		}
		stName = st.Name
		stDesc = st.Description
	}
	var created SessionFileResource
	err := s.events.WithLockedTx(ctx, func(tx *sql.Tx, _ func(contracts.ThreadRef) (*EventTx, error)) error {
		now, err := s.nowMs(ctx)
		if err != nil {
			return err
		}
		var resStr sql.NullString
		var arch, del sql.NullInt64
		err = tx.QueryRowContext(ctx,
			`SELECT resources_json, archived_at, deleted_at FROM session_metadata WHERE session_id = ? AND group_id = ? FOR UPDATE`,
			sessionID, groupID,
		).Scan(&resStr, &arch, &del)
		if errors.Is(err, sql.ErrNoRows) || (err == nil && del.Valid) {
			return &ThreadNotFoundError{Ref: contracts.ThreadRef{SessionID: sessionID, ThreadID: contracts.MainThreadID}}
		}
		if err != nil {
			return err
		}
		if arch.Valid {
			return &InvalidInputError{Message: fmt.Sprintf("Session %s is archived.", sessionID)}
		}
		list := decodeSessionFileResources(contracts.RawJSON(resStr.String))
		usedPaths := make(map[string]struct{}, len(list))
		for _, item := range list {
			if item.MountPath != "" {
				usedPaths[item.MountPath] = struct{}{}
			}
			if item.Type == "memory_store" && item.MemoryStoreID == storeID {
				return &ConflictError{Message: fmt.Sprintf("memory store %q is already attached to session", storeID)}
			}
		}
		mp := dedupMemoryMountPath(contracts.SlugifyMemoryStoreName(stName), usedPaths)
		ts := formatISOMs(now)
		created = SessionFileResource{
			ID:            newRandomID("sesrsc"),
			Type:          "memory_store",
			MemoryStoreID: storeID,
			Access:        access,
			Name:          stName,
			Description:   stDesc,
			Instructions:  instructions,
			MountPath:     mp,
			CreatedAt:     ts,
			UpdatedAt:     ts,
		}
		list = append(list, created)
		b, err := json.Marshal(list)
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx,
			`UPDATE session_metadata SET resources_json = ?, updated_at = ? WHERE session_id = ? AND group_id = ?`,
			string(b), now, sessionID, groupID,
		)
		return err
	})
	if err != nil {
		return nil, err
	}
	return &created, nil
}

// RenderSessionMemoryPrompt builds a system prompt suffix describing attached memory stores and paths.
func (s *SessionMetadataStore) RenderSessionMemoryPrompt(ctx context.Context, groupID, sessionID string) string {
	if s == nil {
		return ""
	}
	groupID = normGroup(groupID)
	list, err := s.ListSessionResources(ctx, groupID, sessionID)
	if err != nil || len(list) == 0 {
		return ""
	}
	var b strings.Builder
	count := 0
	for _, item := range list {
		if item.Type != "memory_store" {
			continue
		}
		if s.memory != nil {
			if _, gErr := s.memory.GetStore(ctx, groupID, item.MemoryStoreID); gErr != nil {
				continue
			}
		}
		if count == 0 {
			b.WriteString("\n\n<memory_stores>\nPersistent memory stores are mounted in your sandbox. Use standard file tools to read or write files under their mount paths.\n")
		}
		count++
		fmt.Fprintf(&b, "- Memory Store %q (id=%s, access=%s, mount_path=%s)\n", item.Name, item.MemoryStoreID, item.Access, item.MountPath)
		if strings.TrimSpace(item.Description) != "" {
			fmt.Fprintf(&b, "  description: %s\n", strings.TrimSpace(item.Description))
		}
		if strings.TrimSpace(item.Instructions) != "" {
			fmt.Fprintf(&b, "  instructions: %s\n", strings.TrimSpace(item.Instructions))
		}
		if s.memory != nil {
			if files, ferr := s.memory.ListAllActiveFiles(ctx, groupID, item.MemoryStoreID); ferr == nil && len(files) > 0 {
				limit := len(files)
				if limit > 50 {
					limit = 50
				}
				b.WriteString("  existing_files:\n")
				for i := 0; i < limit; i++ {
					fmt.Fprintf(&b, "    - %s%s\n", strings.TrimRight(item.MountPath, "/"), files[i].Path)
				}
				if len(files) > limit {
					fmt.Fprintf(&b, "    - ... (%d more files)\n", len(files)-limit)
				}
			}
		}
	}
	if count == 0 {
		return ""
	}
	b.WriteString("</memory_stores>")
	return b.String()
}

func isThreadIdleAndSettled(ctx context.Context, etx *EventTx, ref contracts.ThreadRef) (bool, error) {
	head := etx.Current()
	if head.Status != contracts.ThreadStatusIdle || head.WakeAt != nil || head.SandboxPending != 0 {
		return false, nil
	}
	unconsumed, err := UnconsumedInputsAfter(ctx, etx, ref, head.SettledSeq, nil)
	if err != nil {
		return false, err
	}
	if len(unconsumed) > 0 {
		return false, nil
	}
	ctxHead, err := ReadContext(ctx, etx, ref)
	if err != nil {
		return false, err
	}
	rawRecs := make([]contracts.RawJSON, len(ctxHead.Records))
	for i := range ctxHead.Records {
		rawRecs[i] = ctxHead.Records[i].Record
	}
	return len(PendingToolCalls(rawRecs)) == 0, nil
}

// ArchiveSession atomically archives session_metadata + all threads in canonical lock order
// and settles any non-idle/unsettled threads via SettleThreadTerminalTx.
func (s *SessionMetadataStore) ArchiveSession(ctx context.Context, groupID, sessionID string) (*SessionMetadataRecord, error) {
	return s.stopSession(ctx, groupID, sessionID, false)
}

// DeleteSession atomically soft-deletes a session, revokes active run/work leases, marks
// sandbox volumes pending deletion, and settles active threads via SettleThreadTerminalTx.
func (s *SessionMetadataStore) DeleteSession(ctx context.Context, groupID, sessionID string) (*SessionMetadataRecord, error) {
	return s.stopSession(ctx, groupID, sessionID, true)
}

func (s *SessionMetadataStore) stopSession(ctx context.Context, groupID, sessionID string, deleteMode bool) (*SessionMetadataRecord, error) {
	groupID = normGroup(groupID)
	var touched []contracts.Ring
	var stopOutboxIDs []int64

	err := s.events.WithLockedTx(ctx, func(tx *sql.Tx, lockThread func(contracts.ThreadRef) (*EventTx, error)) error {
		now, err := s.nowMs(ctx)
		if err != nil {
			return err
		}
		// Lock order step 1: session_metadata(session_id) FOR UPDATE
		var existingDel sql.NullInt64
		err = tx.QueryRowContext(ctx,
			`SELECT deleted_at FROM session_metadata WHERE session_id = ? AND group_id = ? FOR UPDATE`,
			sessionID, groupID,
		).Scan(&existingDel)
		if errors.Is(err, sql.ErrNoRows) || (err == nil && existingDel.Valid) {
			return &ThreadNotFoundError{Ref: contracts.ThreadRef{SessionID: sessionID, ThreadID: contracts.MainThreadID}}
		}
		if err != nil {
			return err
		}

		// Lock order step 2: sessions (non-main ASC, then main) FOR UPDATE
		rows, err := tx.QueryContext(ctx,
			`SELECT thread_id, archived_at FROM sessions WHERE session_id = ?
			 ORDER BY CASE WHEN thread_id = ? THEN 1 ELSE 0 END ASC, thread_id ASC`,
			sessionID, contracts.MainThreadID,
		)
		if err != nil {
			return err
		}
		type threadRowInfo struct {
			id         string
			archivedAt sql.NullInt64
		}
		var threadInfos []threadRowInfo
		for rows.Next() {
			var info threadRowInfo
			if err := rows.Scan(&info.id, &info.archivedAt); err != nil {
				rows.Close()
				return err
			}
			threadInfos = append(threadInfos, info)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return err
		}
		rows.Close()

		lockedThreads := make([]*EventTx, 0, len(threadInfos))
		archivedMap := make(map[string]bool, len(threadInfos))
		for _, info := range threadInfos {
			ref := contracts.ThreadRef{SessionID: sessionID, ThreadID: info.id}
			etx, err := lockThread(ref)
			if err != nil {
				return err
			}
			lockedThreads = append(lockedThreads, etx)
			archivedMap[info.id] = info.archivedAt.Valid
		}

		// Lock order step 3: run_leases in same thread order FOR UPDATE
		for _, info := range threadInfos {
			var dummy int64
			_ = tx.QueryRowContext(ctx,
				`SELECT epoch FROM run_leases WHERE session_id = ? AND thread_id = ? FOR UPDATE`,
				sessionID, info.id,
			).Scan(&dummy)
		}

		// Lock order step 4: work(session_id) FOR UPDATE
		var workDummy int64
		_ = tx.QueryRowContext(ctx,
			`SELECT generation FROM work WHERE session_id = ? FOR UPDATE`,
			sessionID,
		).Scan(&workDummy)

		if _, err := tx.ExecContext(ctx,
			`UPDATE run_leases SET lease_until = NULL, owner = NULL, epoch = epoch + 1 WHERE session_id = ?`,
			sessionID,
		); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx,
			`UPDATE work SET state = 'stopped', generation = generation + 1, lease_until = NULL, owner = NULL, updated_at = ?
			 WHERE session_id = ?`,
			now, sessionID,
		); err != nil {
			return err
		}
		if deleteMode {
			if _, err := tx.ExecContext(ctx,
				`UPDATE sandboxes SET state = 'stopping', updated_at = ? WHERE session_id = ? AND state NOT IN ('stopped', 'deleted')`,
				now, sessionID,
			); err != nil {
				return err
			}
		}

		// Settle any active/unsettled threads (non-main before main).
		mainSettledInStop := false
		for _, etx := range lockedThreads {
			ref := etx.Ref()
			if archivedMap[ref.ThreadID] && !deleteMode {
				continue
			}
			idleAndSettled, err := isThreadIdleAndSettled(ctx, etx, ref)
			if err != nil {
				return err
			}
			if !idleAndSettled {
				if ref.ThreadID == contracts.MainThreadID {
					mainSettledInStop = true
				}
				var threadAppended []contracts.StoredEvent
				appendHead := func(evs []contracts.NewEvent) ([]contracts.StoredEvent, error) {
					out, err := AppendAndAdvanceTx(ctx, etx, evs)
					if err != nil {
						return nil, err
					}
					threadAppended = append(threadAppended, out...)
					return out, nil
				}
				if _, err := SettleThreadTerminalTx(ctx, etx, appendHead, ref, contracts.SettleThreadTerminalOptions{
					WriteInterrupt: true,
					StopReason:     contracts.RawJSON(`{"type":"end_turn"}`),
				}); err != nil {
					return err
				}
				curHead := etx.Current()
				types := make([]string, 0, len(threadAppended))
				for _, ev := range threadAppended {
					types = append(types, ev.Type)
				}
				touched = append(touched, contracts.Ring{
					SessionID:      ref.SessionID,
					ThreadID:       ref.ThreadID,
					Seq:            curHead.LastSeq,
					Types:          types,
					WakeAt:         nil,
					SandboxPending: 0,
				})
				if len(threadAppended) > 0 && ref.ThreadID != contracts.MainThreadID {
					mainTx, feedAppended, err := writeThreadFeedTx(ctx, etx, threadAppended)
					if err != nil {
						return err
					}
					if mainTx != nil && len(feedAppended) > 0 {
						mHead := mainTx.Current()
						ftypes := make([]string, 0, len(feedAppended))
						for _, ev := range feedAppended {
							ftypes = append(ftypes, ev.Type)
						}
						touched = append(touched, contracts.Ring{
							SessionID:      sessionID,
							ThreadID:       contracts.MainThreadID,
							Seq:            mHead.LastSeq,
							Types:          ftypes,
							WakeAt:         nil,
							SandboxPending: 0,
						})
					}
				}
			}
		}

		if deleteMode {
			var prevExt string
			_ = tx.QueryRowContext(ctx,
				`SELECT external_status FROM sessions WHERE session_id = ? AND thread_id = ?`,
				sessionID, contracts.MainThreadID,
			).Scan(&prevExt)
			if _, err := tx.ExecContext(ctx,
				`UPDATE session_metadata SET deleted_at = COALESCE(deleted_at, ?), archived_at = COALESCE(archived_at, ?), updated_at = ?
				 WHERE session_id = ? AND group_id = ?`,
				now, now, now, sessionID, groupID,
			); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx,
				`UPDATE sessions SET deleted_at = COALESCE(deleted_at, ?), archived_at = COALESCE(archived_at, ?),
				        external_status = 'terminated', wake_at = NULL, sandbox_pending = 0, updated_at = ?
				 WHERE session_id = ?`,
				now, now, now, sessionID,
			); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx,
				`DELETE FROM session_resource_secrets WHERE session_id = ? AND group_id = ?`,
				sessionID, groupID,
			); err != nil {
				return err
			}
			if s.outbox != nil && prevExt != "terminated" && !mainSettledInStop {
				if ids, oerr := s.outbox.EnqueueWebhookEventsTx(ctx, tx, groupID, "session.status_idled", map[string]any{
					"type":        "session",
					"id":          sessionID,
					"status":      "terminated",
					"stop_reason": map[string]any{"type": "terminated"},
				}, now); oerr != nil {
					return oerr
				} else {
					stopOutboxIDs = append(stopOutboxIDs, ids...)
				}
			}
		} else {
			if _, err := tx.ExecContext(ctx,
				`UPDATE session_metadata SET archived_at = COALESCE(archived_at, ?), updated_at = ?
				 WHERE session_id = ? AND group_id = ?`,
				now, now, sessionID, groupID,
			); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx,
				`UPDATE sessions SET archived_at = COALESCE(archived_at, ?), wake_at = NULL, sandbox_pending = 0, updated_at = ?
				 WHERE session_id = ?`,
				now, now, sessionID,
			); err != nil {
				return err
			}
		}
		if err := enqueueOpenSegmentsUsageReportTx(ctx, tx, s.outbox, &stopOutboxIDs, sessionID, false, now); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx,
			`UPDATE runtime_segments
			 SET ended_at = ?, active_ms = GREATEST(0, ? - started_at), close_reason = 'session_stopped', updated_at = ?
			 WHERE session_id = ? AND ended_at IS NULL`,
			now, now, now, sessionID,
		); err != nil {
			return err
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if s.outbox != nil && len(stopOutboxIDs) > 0 {
		s.outbox.Notify(stopOutboxIDs...)
	}
	if s.doorbell != nil {
		for _, ring := range touched {
			_ = s.doorbell.Notify(ctx, ring)
		}
	}
	if deleteMode {
		return &SessionMetadataRecord{SessionID: sessionID, GroupID: groupID}, nil
	}
	return s.GetSession(ctx, groupID, sessionID)
}

// addEvent counts what one event of a thread used: a model request its tokens, an outcome
// evaluation the tokens of its grader thread, a web_fetch call that ran one request.
func (u *SessionUsageSnapshot) addEvent(ev contracts.StoredEvent) {
	var b struct {
		ModelUsage          TokenUsage `json:"model_usage"`
		ModelAlias          string     `json:"model_alias"`
		Usage               TokenUsage `json:"usage"`
		Name                string     `json:"name"`
		ToolName            string     `json:"tool_name"`
		Result              string     `json:"result"`
		EvaluatedPermission string     `json:"evaluated_permission"`
	}
	switch ev.Type {
	case "span.model_request_end":
		if json.Unmarshal(ev.Body, &b) == nil {
			u.add(b.ModelUsage)
			addModel(&u.NamedModels, b.ModelAlias, b.ModelUsage)
		}
	case "span.outcome_evaluation_end":
		if json.Unmarshal(ev.Body, &b) == nil {
			u.add(b.Usage)
		}
	case "agent.tool_use":
		if json.Unmarshal(ev.Body, &b) == nil && b.Name == "web_fetch" && b.EvaluatedPermission == "allow" {
			u.WebFetchRequests++
		}
	case "user.tool_confirmation":
		if json.Unmarshal(ev.Body, &b) == nil && b.ToolName == "web_fetch" && b.Result == "allow" {
			u.WebFetchRequests++
		}
	}
}

// projectUsageWithQueryer folds the events after sessions.usage_projected_seq into the
// thread's usage.
func projectUsageWithQueryer(ctx context.Context, q queryRunner, persist bool, ref contracts.ThreadRef) (SessionUsageSnapshot, error) {
	var projectedSeq int64
	var snapRaw sql.NullString
	err := q.QueryRowContext(ctx,
		`SELECT usage_projected_seq, usage_snapshot_json FROM sessions WHERE session_id = ? AND thread_id = ?`,
		ref.SessionID, ref.ThreadID,
	).Scan(&projectedSeq, &snapRaw)
	if err != nil {
		return SessionUsageSnapshot{}, err
	}
	var state SessionUsageSnapshot
	if snapRaw.Valid && snapRaw.String != "" {
		_ = json.Unmarshal([]byte(snapRaw.String), &state)
	}
	events, err := readEvents(ctx, q, ref, contracts.EventQuery{
		AfterSeq: projectedSeq,
		Order:    "asc",
	})
	if err != nil || len(events) == 0 {
		return state, err
	}
	for _, ev := range events {
		state.addEvent(ev)
	}
	if lastSeq := events[len(events)-1].Seq; persist && lastSeq > projectedSeq {
		b, _ := json.Marshal(state)
		_, _ = q.ExecContext(ctx,
			`UPDATE sessions SET usage_projected_seq = ?, usage_snapshot_json = ?
			 WHERE session_id = ? AND thread_id = ? AND usage_projected_seq = ?`,
			lastSeq, string(b), ref.SessionID, ref.ThreadID, projectedSeq,
		)
	}
	return state, nil
}

func (s *SessionMetadataStore) ProjectUsage(ctx context.Context, ref contracts.ThreadRef) (SessionUsageSnapshot, error) {
	return projectUsageWithQueryer(ctx, s.db, true, ref)
}

func aggregateSessionUsageWithQueryer(ctx context.Context, q queryRunner, sessionID string, persist bool) (SessionUsageSnapshot, error) {
	rows, err := q.QueryContext(ctx,
		`SELECT thread_id FROM sessions WHERE session_id = ? AND deleted_at IS NULL`,
		sessionID,
	)
	if err != nil {
		return SessionUsageSnapshot{}, err
	}
	var threadIDs []string
	for rows.Next() {
		var tid string
		if err := rows.Scan(&tid); err != nil {
			_ = rows.Close()
			return SessionUsageSnapshot{}, err
		}
		if contracts.IsGraderThreadID(tid) {
			continue
		}
		threadIDs = append(threadIDs, tid)
	}
	rowErr := rows.Err()
	_ = rows.Close()
	if rowErr != nil {
		return SessionUsageSnapshot{}, rowErr
	}
	var total SessionUsageSnapshot
	for _, tid := range threadIDs {
		snap, err := projectUsageWithQueryer(ctx, q, persist, contracts.ThreadRef{SessionID: sessionID, ThreadID: tid})
		if err != nil {
			return SessionUsageSnapshot{}, err
		}
		total.add(snap.TokenUsage)
		total.WebSearchRequests += snap.WebSearchRequests
		total.WebFetchRequests += snap.WebFetchRequests
		for alias, t := range snap.NamedModels {
			addModel(&total.NamedModels, alias, t)
		}
	}
	return total, nil
}

// AggregateSessionUsage sums projected usage across main and all non-grader child threads.
// Grader thread usage is already accounted on main via span.outcome_evaluation_end.
func (s *SessionMetadataStore) AggregateSessionUsage(ctx context.Context, sessionID string) (SessionUsageSnapshot, error) {
	return aggregateSessionUsageWithQueryer(ctx, s.db, sessionID, true)
}

func newRandomID(prefix string) string {
	var b [10]byte
	_, _ = rand.Read(b[:])
	return prefix + "_" + hex.EncodeToString(b[:])
}

func newValidationErr(status int, errType contracts.APIErrorType, msg string) *contracts.ValidationError {
	return &contracts.ValidationError{
		Status:  status,
		Payload: contracts.NewAPIError(errType, msg),
	}
}

// SessionRoutingInfo holds group, model_alias, and the harness build the session is bound
// to, for Runner/HostCallbacks.
type SessionRoutingInfo struct {
	GroupID      string
	AgentID      string
	AgentVersion int64
	Harness      contracts.HarnessBinding
	ModelAlias   string
}

func (s *SessionMetadataStore) GetSessionRouting(ctx context.Context, sessionID string) (*SessionRoutingInfo, error) {
	var info SessionRoutingInfo
	var del sql.NullInt64
	h := &info.Harness
	err := s.db.QueryRowContext(ctx,
		`SELECT group_id, agent_id, agent_version, harness_id, harness_version, harness_driver_digest, harness_worker_sha256, model_alias, deleted_at
		 FROM session_metadata WHERE session_id = ?`,
		sessionID,
	).Scan(&info.GroupID, &info.AgentID, &info.AgentVersion, &h.ID, &h.Version, &h.DriverDigest, &h.WorkerSHA256, &info.ModelAlias, &del)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && del.Valid) {
		return nil, &ThreadNotFoundError{Ref: contracts.ThreadRef{SessionID: sessionID, ThreadID: contracts.MainThreadID}}
	}
	if err != nil {
		return nil, err
	}
	return &info, nil
}

// BindHarness binds a session created before bindings were stored to the build it runs
// with the first time it runs: its version and digests. A session that has digests keeps
// them.
func (s *SessionMetadataStore) BindHarness(ctx context.Context, sessionID string, build contracts.HarnessDeclaration) error {
	_, err := s.db.ExecContext(ctx,
		`UPDATE session_metadata SET harness_version = ?, harness_driver_digest = ?, harness_worker_sha256 = ?
		 WHERE session_id = ? AND harness_id = ? AND harness_driver_digest = ''`,
		build.Version, build.DriverDigest, build.WorkerArtifactSHA256, sessionID, build.ID,
	)
	return err
}

// BoundHarnesses gives the builds that the sessions that are not archived are bound to.
func BoundHarnesses(ctx context.Context, db *sql.DB) ([]contracts.HarnessBinding, error) {
	rows, err := db.QueryContext(ctx,
		`SELECT DISTINCT harness_id, harness_version, harness_driver_digest, harness_worker_sha256
		 FROM session_metadata WHERE archived_at IS NULL AND deleted_at IS NULL`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []contracts.HarnessBinding
	for rows.Next() {
		var b contracts.HarnessBinding
		if err := rows.Scan(&b.ID, &b.Version, &b.DriverDigest, &b.WorkerSHA256); err != nil {
			return nil, err
		}
		out = append(out, b)
	}
	return out, rows.Err()
}

// SessionNetworkingPolicy is the parsed environment networking policy exposed to runners.
type SessionNetworkingPolicy struct {
	Type            string   `json:"type"`
	AllowMCPServers bool     `json:"allow_mcp_servers"`
	AllowedHosts    []string `json:"allowed_hosts,omitempty"`
}

// ParseSessionNetworking parses environment networking JSON with fail-closed defaults.
func ParseSessionNetworking(raw contracts.RawJSON) SessionNetworkingPolicy {
	pol := SessionNetworkingPolicy{Type: "limited", AllowMCPServers: false}
	if len(raw) == 0 {
		return pol
	}
	var parsed struct {
		Type            string   `json:"type"`
		AllowMCPServers *bool    `json:"allow_mcp_servers"`
		AllowedHosts    []string `json:"allowed_hosts"`
	}
	if json.Unmarshal(raw, &parsed) != nil {
		return pol
	}
	t := strings.TrimSpace(parsed.Type)
	if t == "unrestricted" {
		pol.Type = "unrestricted"
		pol.AllowMCPServers = true
	} else {
		pol.Type = "limited"
		pol.AllowMCPServers = false
	}
	if parsed.AllowMCPServers != nil {
		pol.AllowMCPServers = *parsed.AllowMCPServers
	}
	pol.AllowedHosts = parsed.AllowedHosts
	return pol
}

// IsMCPAllowedByNetworking returns whether an environment networking JSON allows remote MCP servers.
func IsMCPAllowedByNetworking(raw contracts.RawJSON) bool {
	return ParseSessionNetworking(raw).AllowMCPServers
}

func agentUsesMCPServers(agentRaw contracts.RawJSON) bool {
	var ag struct {
		MCPServers []any `json:"mcp_servers"`
		Tools      []struct {
			Type string `json:"type"`
		} `json:"tools"`
	}
	if json.Unmarshal(agentRaw, &ag) != nil {
		return false
	}
	if len(ag.MCPServers) > 0 {
		return true
	}
	for _, t := range ag.Tools {
		if t.Type == "mcp_toolset" {
			return true
		}
	}
	return false
}

// GetSessionNetworking returns the frozen environment networking JSON for sessionID.
func (s *SessionMetadataStore) GetSessionNetworking(ctx context.Context, sessionID string) (contracts.RawJSON, error) {
	if s == nil {
		return contracts.RawJSON(`{"type":"limited","allow_mcp_servers":false}`), nil
	}
	var envSnap, envID sql.NullString
	var groupID string
	var del sql.NullInt64
	err := s.db.QueryRowContext(ctx,
		`SELECT group_id, environment_id, environment_snapshot_json, deleted_at FROM session_metadata WHERE session_id = ?`,
		sessionID,
	).Scan(&groupID, &envID, &envSnap, &del)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && del.Valid) {
		return nil, &ThreadNotFoundError{Ref: contracts.ThreadRef{SessionID: sessionID, ThreadID: contracts.MainThreadID}}
	}
	if err != nil {
		return nil, err
	}
	if envSnap.Valid && strings.TrimSpace(envSnap.String) != "" {
		var snap struct {
			Networking contracts.RawJSON `json:"networking"`
		}
		if json.Unmarshal([]byte(envSnap.String), &snap) == nil && len(snap.Networking) > 0 {
			pol := ParseSessionNetworking(snap.Networking)
			b, _ := json.Marshal(pol)
			return contracts.RawJSON(b), nil
		}
	}
	if envID.Valid && envID.String != "" {
		var netStr sql.NullString
		if s.db.QueryRowContext(ctx, `SELECT networking_json FROM environments WHERE env_id = ? AND group_id = ?`, envID.String, groupID).Scan(&netStr) == nil && netStr.Valid {
			pol := ParseSessionNetworking(contracts.RawJSON(netStr.String))
			b, _ := json.Marshal(pol)
			return contracts.RawJSON(b), nil
		}
	}
	return contracts.RawJSON(`{"type":"limited","allow_mcp_servers":false}`), nil
}

// IsMCPAllowedForSession returns whether the session's frozen environment permits MCP connections.
func (s *SessionMetadataStore) IsMCPAllowedForSession(ctx context.Context, sessionID string) (bool, error) {
	netJSON, err := s.GetSessionNetworking(ctx, sessionID)
	if err != nil {
		return false, err
	}
	return IsMCPAllowedByNetworking(netJSON), nil
}

func sanitizeSkillPromptToken(v string) string {
	return strings.NewReplacer("\r", "", "\n", "", "<", "", ">", "").Replace(v)
}

// RenderSessionSystemSuffix returns the combined prompt suffix for session memory stores and mounted skill companion files.
func (s *SessionMetadataStore) RenderSessionSystemSuffix(ctx context.Context, groupID, sessionID string) string {
	if s == nil {
		return ""
	}
	groupID = normGroup(groupID)
	var b strings.Builder
	b.WriteString(s.RenderSessionMemoryPrompt(ctx, groupID, sessionID))
	if s.agents != nil && s.skills != nil {
		if agentRaw, err := s.agents.GetSessionAgent(ctx, sessionID); err == nil && len(agentRaw) > 0 {
			var ag struct {
				Skills []struct {
					Type    string `json:"type"`
					SkillID string `json:"skill_id"`
					Name    string `json:"name"`
					Version string `json:"version"`
				} `json:"skills"`
			}
			if json.Unmarshal(agentRaw, &ag) == nil && len(ag.Skills) > 0 {
				var mountedLines []string
				for _, sk := range ag.Skills {
					if sk.Type == "anthropic" {
						continue
					}
					key := strings.TrimSpace(sk.SkillID)
					if key == "" {
						key = strings.TrimSpace(sk.Name)
					}
					bnd, bErr := s.skills.LoadSkillMountBundle(ctx, groupID, key, sk.Version)
					if bErr != nil || bnd == nil || len(bnd.Files) <= 1 {
						continue
					}
					const maxList = 16
					limit := len(bnd.Files)
					if limit > maxList {
						limit = maxList
					}
					paths := make([]string, 0, limit)
					for i := 0; i < limit; i++ {
						cleanRel := sanitizeSkillPromptToken(strings.TrimLeft(bnd.Files[i].RelPath, "/"))
						paths = append(paths, sanitizeSkillPromptToken(strings.TrimRight(bnd.MountPath, "/"))+"/"+cleanRel)
					}
					suffix := ""
					if len(bnd.Files) > maxList {
						suffix = ", ..."
					}
					line := fmt.Sprintf("- Skill %q mounted read-only at %s (%d files: %s%s)", sanitizeSkillPromptToken(bnd.Slug), sanitizeSkillPromptToken(bnd.MountPath), len(bnd.Files), strings.Join(paths, ", "), suffix)
					mountedLines = append(mountedLines, line)
				}
				if len(mountedLines) > 0 {
					const maxSkillPromptBytes = 4096
					var sb strings.Builder
					sb.WriteString("\n\n<mounted_skills>\nCompanion skill files are mounted read-only inside the sandbox:")
					for _, line := range mountedLines {
						if sb.Len()+len(line)+len("\n</mounted_skills>")+1 > maxSkillPromptBytes {
							sb.WriteString("\n- ...")
							break
						}
						sb.WriteByte('\n')
						sb.WriteString(line)
					}
					sb.WriteString("\n</mounted_skills>")
					b.WriteString(sb.String())
				}
			}
		}
	}
	return b.String()
}
