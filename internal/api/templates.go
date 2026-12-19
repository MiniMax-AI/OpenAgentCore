package api

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/MiniMax-AI/OpenAgentCore/internal/contracts"
	"github.com/MiniMax-AI/OpenAgentCore/internal/store"
)

// A template is a working setup saved as one document (store.TemplateDocument). Saving
// one takes the document itself, or the ids of an agent and an environment to read it
// from. Using one makes a copy of what it holds in the caller's space; the copy says in
// its metadata which template and version it came from, and later versions leave it alone.

// The metadata keys of what a template made.
const (
	metaTemplateID      = "template_id"
	metaTemplateVersion = "template_version"
)

// templateView is a template as the API gives it: what the server says of it, then the
// document.
type templateView struct {
	Type      string `json:"type"`
	ID        string `json:"id"`
	Version   int64  `json:"version"`
	Published bool   `json:"published"`
	CreatedAt string `json:"created_at"`
	UpdatedAt string `json:"updated_at"`
	store.TemplateDocument
}

// presentTemplate gives the whole template, or with files false what a list shows: all
// but the files of its skills.
func presentTemplate(rec *store.TemplateRecord, files bool) templateView {
	view := templateView{
		Type: "template", ID: rec.ID, Version: rec.Version, Published: rec.PublishedAt != nil,
		CreatedAt: isoMs(rec.CreatedAt), UpdatedAt: isoMs(rec.UpdatedAt),
	}
	_ = json.Unmarshal(rec.Body, &view.TemplateDocument)
	if !files {
		for i := range view.Skills {
			view.Skills[i].Files = nil
		}
	}
	return view
}

// writeTemplate answers with a template as it is exported: "<", ">" and "&" in a prompt or
// a script as written, not as escapes.
func writeTemplate(w http.ResponseWriter, view templateView) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(view)
}

func templateInvalid(format string, args ...any) error {
	return &store.InvalidInputError{Message: fmt.Sprintf(format, args...)}
}

// strictJSON decodes raw into out and refuses fields out does not have.
func strictJSON(raw []byte, out any) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	return dec.Decode(out)
}

// applyTemplateWrite puts what a create or update request states into doc: the fields of
// the document, or agent_id and environment_id to read those parts from what the space has.
// A part given as null is removed.
func (cp *ControlPlane) applyTemplateWrite(ctx context.Context, groupID string, doc *store.TemplateDocument, raw []byte) error {
	obj, err := store.ParseOrderedObject(raw)
	if err != nil {
		return templateInvalid("request body must be a JSON object")
	}
	var agentID, environmentID string
	for _, k := range obj.Keys {
		v := obj.Fields[k]
		var err error
		switch k {
		case "type", "id", "version", "published", "created_at", "updated_at":
			// What the server says of a template. A template read from the API carries them.
		case "name":
			err = json.Unmarshal(v, &doc.Name)
		case "description":
			err = json.Unmarshal(v, &doc.Description)
		case "icon":
			err = json.Unmarshal(v, &doc.Icon)
		case "author":
			err = json.Unmarshal(v, &doc.Author)
		case "tags":
			doc.Tags = nil
			err = json.Unmarshal(v, &doc.Tags)
		case "examples":
			doc.Examples = nil
			err = json.Unmarshal(v, &doc.Examples)
		case "agent":
			if doc.Agent = nil; string(v) == "null" {
				doc.Skills = nil
			} else {
				doc.Agent = contracts.RawJSON(v)
			}
		case "environment":
			doc.Environment = nil
			err = strictJSON(v, &doc.Environment)
		case "skills":
			doc.Skills = nil
			err = strictJSON(v, &doc.Skills)
		case "requires":
			doc.Requires = nil
			err = json.Unmarshal(v, &doc.Requires)
		case "agent_id":
			err = json.Unmarshal(v, &agentID)
		case "environment_id":
			err = json.Unmarshal(v, &environmentID)
		default:
			return templateInvalid("a template has no field %q", k)
		}
		if err != nil {
			return templateInvalid("%s: %s", k, strings.TrimPrefix(err.Error(), "json: "))
		}
	}
	has := func(k string) bool { _, ok := obj.Fields[k]; return ok }
	if agentID != "" {
		if has("agent") || has("skills") {
			return templateInvalid("agent_id saves the agent and its skills as they are now; leave out agent and skills")
		}
		if doc.Agent, doc.Skills, err = cp.templateAgentFrom(ctx, groupID, agentID); err != nil {
			return err
		}
	}
	if environmentID != "" {
		if has("environment") {
			return templateInvalid("environment_id saves the environment as it is now; leave out environment")
		}
		if doc.Environment, err = cp.templateEnvironmentFrom(ctx, groupID, environmentID); err != nil {
			return err
		}
	}
	return checkTemplate(doc)
}

// withoutTemplateKeys drops from a metadata object what using a template wrote there.
func withoutTemplateKeys(raw contracts.RawJSON) contracts.RawJSON {
	obj, err := store.ParseOrderedObject(raw)
	if err != nil {
		return raw
	}
	obj.Delete(metaTemplateID)
	obj.Delete(metaTemplateVersion)
	out, _ := obj.MarshalRaw()
	return out
}

// templateAgentFrom reads an agent of the space as a template holds it: its latest version
// without its ids and vaults, its skills by name, and the files of the skill versions it
// is pinned to.
func (cp *ControlPlane) templateAgentFrom(ctx context.Context, groupID, agentID string) (contracts.RawJSON, []store.TemplateSkill, error) {
	head, err := cp.Agents.GetAgentHead(ctx, groupID, agentID, nil)
	if err != nil {
		return nil, nil, err
	}
	obj, err := store.ParseOrderedObject(head.Body)
	if err != nil {
		return nil, nil, err
	}
	for _, k := range []string{"id", "version", "vault_ids"} {
		obj.Delete(k)
	}
	// The harness by name: its version is the installation's.
	var pinned struct {
		ID string `json:"id"`
	}
	if json.Unmarshal(obj.Fields["harness"], &pinned) == nil && pinned.ID != "" {
		b, _ := json.Marshal(pinned)
		obj.Set("harness", b)
	}
	if meta, ok := obj.Fields["metadata"]; ok {
		obj.Set("metadata", withoutTemplateKeys(meta))
	}
	var refs []struct {
		SkillID string `json:"skill_id"`
		Version string `json:"version"`
	}
	_ = json.Unmarshal(obj.Fields["skills"], &refs)
	var skills []store.TemplateSkill
	names := make([]map[string]string, 0, len(refs))
	for _, ref := range refs {
		if cp.Skills == nil {
			return nil, nil, templateInvalid("skills store is not configured")
		}
		skill, err := cp.Skills.GetSkill(ctx, groupID, ref.SkillID)
		if err != nil {
			return nil, nil, err
		}
		bundle, err := cp.Skills.LoadSkillMountBundle(ctx, groupID, ref.SkillID, ref.Version)
		if err != nil {
			return nil, nil, err
		}
		if bundle == nil {
			return nil, nil, templateInvalid("version %s of the skill %s, which agent %s uses, is no longer there", ref.Version, skill.Name, head.Name)
		}
		one := store.TemplateSkill{Name: skill.Name, DisplayName: skill.DisplayName}
		for _, f := range bundle.Files {
			file := store.TemplateSkillFile{Path: f.RelPath}
			if utf8.Valid(f.Content) {
				text := string(f.Content)
				file.Content = &text
			} else {
				file.ContentBase64 = base64.StdEncoding.EncodeToString(f.Content)
			}
			one.Files = append(one.Files, file)
		}
		skills = append(skills, one)
		names = append(names, map[string]string{"name": skill.Name})
	}
	if len(refs) > 0 {
		b, _ := json.Marshal(names)
		obj.Set("skills", b)
	}
	raw, err := obj.MarshalRaw()
	return raw, skills, err
}

// templateEnvironmentFrom reads an environment of the space as a create request would
// state it. networking is given only when the config does not already say the same.
func (cp *ControlPlane) templateEnvironmentFrom(ctx context.Context, groupID, envID string) (*store.TemplateEnvironment, error) {
	rec, err := cp.Envs.Get(ctx, groupID, envID)
	if err != nil {
		return nil, err
	}
	env := &store.TemplateEnvironment{Name: rec.Name, Description: rec.Description, Config: rec.ConfigJSON}
	_, fromConfig := environmentKindAndNetworking(rec.ConfigJSON, nil)
	if len(fromConfig) == 0 {
		fromConfig = contracts.RawJSON(`{"type":"unrestricted"}`)
	}
	a, _ := store.CanonicalJSON(fromConfig)
	if b, _ := store.CanonicalJSON(rec.NetworkingJSON); a != b {
		env.Networking = rec.NetworkingJSON
	}
	if meta := withoutTemplateKeys(rec.MetadataJSON); string(meta) != "{}" {
		env.Metadata = meta
	}
	return env, nil
}

func checkTemplateText(field, value string, max int, required bool) (string, error) {
	value = strings.TrimSpace(value)
	if value == "" && required {
		return "", templateInvalid("%s is required", field)
	}
	if utf8.RuneCountInString(value) > max {
		return "", templateInvalid("%s takes at most %d characters", field, max)
	}
	return value, nil
}

func checkTemplateList(field string, values []string, maxItems, maxLen int) ([]string, error) {
	if len(values) > maxItems {
		return nil, templateInvalid("%s takes at most %d entries", field, maxItems)
	}
	var out []string
	for i, v := range values {
		v, err := checkTemplateText(fmt.Sprintf("%s[%d]", field, i), v, maxLen, true)
		if err != nil {
			return nil, err
		}
		if slices.Contains(out, v) {
			return nil, templateInvalid("%s lists %q twice", field, v)
		}
		out = append(out, v)
	}
	return out, nil
}

// checkTemplate checks a document and puts it in the form it is stored in. It refuses what
// a template must not hold: ids of the space it came from, vaults, and a secret written
// into the agent where its credentials declaration cannot stand for it.
func checkTemplate(doc *store.TemplateDocument) error {
	var err error
	if doc.Name, err = checkTemplateText("name", doc.Name, 128, true); err != nil {
		return err
	}
	if doc.Description, err = checkTemplateText("description", doc.Description, 2000, false); err != nil {
		return err
	}
	if doc.Icon, err = checkTemplateText("icon", doc.Icon, 16, false); err != nil {
		return err
	}
	if doc.Author, err = checkTemplateText("author", doc.Author, 128, false); err != nil {
		return err
	}
	if doc.Tags, err = checkTemplateList("tags", doc.Tags, 16, 32); err != nil {
		return err
	}
	if doc.Examples, err = checkTemplateList("examples", doc.Examples, 16, 2000); err != nil {
		return err
	}
	if len(doc.Agent) == 0 && doc.Environment == nil {
		return templateInvalid("a template holds an agent, an environment, or both: give agent or agent_id, environment or environment_id")
	}
	if len(doc.Requires) > 0 && len(doc.Agent) == 0 {
		return templateInvalid("requires names what a harness needs to run the template's agent, and the template holds no agent")
	}
	for i, c := range doc.Requires {
		if !slices.Contains(contracts.HarnessCapabilities, c) {
			return templateInvalid("requires[%d] %q is not a capability; the capabilities are %s", i, c, strings.Join(contracts.HarnessCapabilities, ", "))
		}
		if slices.Contains(doc.Requires[:i], c) {
			return templateInvalid("requires lists %q twice", c)
		}
	}
	var named []string
	if len(doc.Agent) > 0 {
		if doc.Agent, named, err = checkTemplateAgent(doc.Agent); err != nil {
			return err
		}
	}
	if env := doc.Environment; env != nil {
		if err := checkTemplateEnvironment(env); err != nil {
			return err
		}
	}
	// The skills are the ones the agent names, each with its files.
	var bundled []string
	for _, sk := range doc.Skills {
		bundled = append(bundled, sk.Name)
	}
	for _, name := range named {
		if !slices.Contains(bundled, name) {
			return templateInvalid("the agent names the skill %q, and skills does not hold it", name)
		}
	}
	for _, name := range bundled {
		if !slices.Contains(named, name) {
			return templateInvalid("skills holds %q, which the agent does not name", name)
		}
	}
	_, err = templateSkillUploads(doc.Skills)
	return err
}

// checkTemplateAgent checks the agent of a template and returns it with its model in
// object form and its skills as names, and those names.
func checkTemplateAgent(raw contracts.RawJSON) (contracts.RawJSON, []string, error) {
	obj, err := store.ParseOrderedObject(raw)
	if err != nil {
		return nil, nil, templateInvalid("agent must be an object: an agent's definition")
	}
	for _, k := range []string{"id", "version", "type", "created_at", "updated_at", "archived_at"} {
		if _, there := obj.Fields[k]; there {
			return nil, nil, templateInvalid("agent.%s belongs to one agent in one space, not to a template; leave it out, or save from the agent with agent_id", k)
		}
	}
	if _, there := obj.Fields["vault_ids"]; there {
		return nil, nil, templateInvalid("agent.vault_ids names vaults of one space; a template says what the agent needs in agent.credentials")
	}
	for _, key := range []string{"model", "fallback_model"} {
		var model string
		if json.Unmarshal(obj.Fields[key], &model) == nil && strings.TrimSpace(model) != "" {
			b, _ := json.Marshal(map[string]string{"id": strings.TrimSpace(model)})
			obj.Set(key, b)
		}
	}
	var skills []map[string]any
	if rawSkills, there := obj.Fields["skills"]; there && string(rawSkills) != "null" {
		if err := json.Unmarshal(rawSkills, &skills); err != nil {
			return nil, nil, templateInvalid("agent.skills must be a list of {name}")
		}
	}
	names := make([]string, 0, len(skills))
	byName := make([]map[string]string, 0, len(skills))
	for i, sk := range skills {
		name, _ := sk["name"].(string)
		for k := range sk {
			if k != "name" && !(k == "type" && sk[k] == "custom") {
				return nil, nil, templateInvalid("agent.skills[%d].%s: a template names its skills by name only, and holds their files in skills", i, k)
			}
		}
		if name == "" {
			return nil, nil, templateInvalid("agent.skills[%d].name is required", i)
		}
		names = append(names, name)
		byName = append(byName, map[string]string{"name": name})
	}
	if len(skills) > 0 {
		b, _ := json.Marshal(byName)
		obj.Set("skills", b)
	}
	var servers []struct {
		Name      string         `json:"name"`
		URL       string         `json:"url"`
		Headers   map[string]any `json:"headers"`
		Transport struct {
			Headers map[string]any `json:"headers"`
		} `json:"transport"`
	}
	_ = json.Unmarshal(obj.Fields["mcp_servers"], &servers)
	for _, srv := range servers {
		if len(srv.Headers)+len(srv.Transport.Headers) > 0 {
			return nil, nil, templateInvalid("the MCP server %q of the agent carries headers, which may hold a token. A template holds no secret: remove the headers and let whoever uses the template add a credential for %s to a vault", srv.Name, srv.URL)
		}
		if u, err := url.Parse(srv.URL); err == nil && u.User != nil {
			return nil, nil, templateInvalid("the address of the MCP server %q of the agent carries a user name or password. A template holds no secret: remove it from the address", srv.Name)
		}
	}
	out, err := obj.MarshalRaw()
	if err != nil {
		return nil, nil, err
	}
	if ids := store.AgentSubagentIDs(out); len(ids) > 0 {
		return nil, nil, templateInvalid("the agent hands work to other agents of its space (%s). A template holds one agent: remove them from multiagent first", strings.Join(ids, ", "))
	}
	if err := contracts.ValidateCreateAgentRequest(contracts.DialectMA, out); err != nil {
		return nil, nil, err
	}
	// The rules an agent is saved under, checked on it as a first version would be.
	probe, _ := store.ParseOrderedObject(out)
	probe.Set("id", json.RawMessage(`"agent"`))
	probe.Set("version", json.RawMessage(`1`))
	snapshot, _ := probe.MarshalRaw()
	if _, err := store.ValidateAgentSnapshot(snapshot); err != nil {
		return nil, nil, err
	}
	if _, _, err := store.AgentCredentials(out); err != nil {
		return nil, nil, err
	}
	return out, names, nil
}

func checkTemplateEnvironment(env *store.TemplateEnvironment) error {
	probe, err := json.Marshal(map[string]any{"name": env.Name, "config": env.Config})
	if err != nil {
		return templateInvalid("environment.config must be an object")
	}
	if err := contracts.ValidateCreateEnvironmentRequest(probe); err != nil {
		return err
	}
	if err := validateRawNetworkingJSON(env.Networking); err != nil {
		return err
	}
	if len(env.Metadata) > 0 {
		var meta map[string]any
		if json.Unmarshal(env.Metadata, &meta) != nil || meta == nil {
			return templateInvalid("environment.metadata must be an object")
		}
	}
	return nil
}

// templateSkillUploads turns the skills of a template into uploads, and checks each as an
// upload is checked.
func templateSkillUploads(skills []store.TemplateSkill) ([]store.TemplateSkillUpload, error) {
	out := make([]store.TemplateSkillUpload, 0, len(skills))
	for i, sk := range skills {
		up := store.TemplateSkillUpload{Name: sk.Name, DisplayName: sk.DisplayName}
		for _, f := range sk.Files {
			at := fmt.Sprintf("skills[%d] %s: %s", i, sk.Name, f.Path)
			var content []byte
			switch {
			case f.Content != nil && f.ContentBase64 != "":
				return nil, templateInvalid("%s has content and content_base64; a file has one", at)
			case f.Content != nil:
				content = []byte(*f.Content)
			default:
				var err error
				if content, err = base64.StdEncoding.DecodeString(f.ContentBase64); err != nil {
					return nil, templateInvalid("%s: content_base64 is not base64", at)
				}
			}
			up.Files = append(up.Files, store.SkillUploadFile{RelPath: sk.Name + "/" + f.Path, Content: content})
		}
		slug, _, _, _, _, err := store.ParseUploadedSkillFiles(sk.DisplayName, up.Files)
		if err != nil {
			return nil, templateInvalid("skills[%d] %s: %s", i, sk.Name, err.Error())
		}
		if slug != sk.Name {
			return nil, templateInvalid("skills[%d] is called %q, and its SKILL.md names it %q", i, sk.Name, slug)
		}
		out = append(out, up)
	}
	return out, nil
}

func (cp *ControlPlane) handleTemplates(w http.ResponseWriter, r *http.Request, dialect contracts.Dialect, rest []string) {
	if dialect == contracts.DialectCMA || cp.Templates == nil {
		writeAPIError(w, http.StatusNotFound, contracts.NewAPIError(contracts.ErrorTypeNotFound, "templates is only available on /v1"))
		return
	}
	p, _ := PrincipalFromContext(r.Context())
	ctx := r.Context()
	q := r.URL.Query()
	limit, _ := strconv.Atoi(q.Get("limit"))

	switch {
	case len(rest) == 0 && r.Method == http.MethodGet:
		list, next, err := cp.Templates.List(ctx, p.GroupID, limit, q.Get("page"))
		if err != nil {
			writeStoreError(w, err)
			return
		}
		out := make([]templateView, 0, len(list))
		for i := range list {
			out = append(out, presentTemplate(&list[i], false))
		}
		writeJSON(w, http.StatusOK, map[string]any{"data": out, "next_page": nextPageValue(next)})

	case len(rest) == 0:
		raw, err := readBodyLimited(r)
		if err != nil {
			writeStoreError(w, err)
			return
		}
		var doc store.TemplateDocument
		if err := cp.applyTemplateWrite(ctx, p.GroupID, &doc, raw); err != nil {
			writeStoreError(w, err)
			return
		}
		body, err := doc.Marshal()
		if err != nil {
			writeStoreError(w, err)
			return
		}
		rec, err := cp.Templates.Create(ctx, p.GroupID, doc.Name, body)
		if err != nil {
			writeStoreError(w, err)
			return
		}
		writeTemplate(w, presentTemplate(rec, true))

	case len(rest) == 1 && r.Method == http.MethodGet:
		var version *int64
		if vs := q.Get("version"); vs != "" {
			v, err := strconv.ParseInt(vs, 10, 64)
			if err != nil || v < 1 {
				writeStoreError(w, templateInvalid("version must be a positive integer"))
				return
			}
			version = &v
		}
		rec, err := cp.Templates.Get(ctx, p.GroupID, rest[0], version)
		if err != nil {
			writeStoreError(w, err)
			return
		}
		writeTemplate(w, presentTemplate(rec, true))

	case len(rest) == 1 && r.Method == http.MethodDelete:
		if err := cp.Templates.Delete(ctx, p.GroupID, p.Admin, rest[0]); err != nil {
			writeStoreError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"type": "template_deleted", "id": rest[0]})

	case len(rest) == 1:
		raw, err := readBodyLimited(r)
		if err != nil {
			writeStoreError(w, err)
			return
		}
		rec, err := cp.Templates.Update(ctx, p.GroupID, p.Admin, rest[0], func(cur *store.TemplateRecord) (string, contracts.RawJSON, error) {
			var doc store.TemplateDocument
			if err := json.Unmarshal(cur.Body, &doc); err != nil {
				return "", nil, err
			}
			if err := cp.applyTemplateWrite(ctx, p.GroupID, &doc, raw); err != nil {
				return "", nil, err
			}
			body, err := doc.Marshal()
			return doc.Name, body, err
		})
		if err != nil {
			writeStoreError(w, err)
			return
		}
		writeTemplate(w, presentTemplate(rec, true))

	case len(rest) == 2 && rest[1] == "versions":
		list, next, err := cp.Templates.ListVersions(ctx, p.GroupID, rest[0], limit, q.Get("page"))
		if err != nil {
			writeStoreError(w, err)
			return
		}
		out := make([]templateView, 0, len(list))
		for i := range list {
			out = append(out, presentTemplate(&list[i], false))
		}
		writeJSON(w, http.StatusOK, map[string]any{"data": out, "next_page": nextPageValue(next)})

	case len(rest) == 2 && rest[1] == "use":
		cp.useTemplate(w, r, p.GroupID, rest[0])

	case len(rest) == 2 && (rest[1] == "publish" || rest[1] == "unpublish"):
		// A published template is the installation's: every space lists, reads and uses it.
		if !requireAdmin(w, p, rest[1]+" a template") {
			return
		}
		rec, err := cp.Templates.SetPublished(ctx, p.GroupID, rest[0], rest[1] == "publish")
		if err != nil {
			writeStoreError(w, err)
			return
		}
		writeTemplate(w, presentTemplate(rec, true))

	default:
		writeAPIError(w, http.StatusNotFound, contracts.NewAPIError(contracts.ErrorTypeNotFound, "unknown templates endpoint"))
	}
}

// withTemplateKeys adds to a metadata object which template made its owner.
func withTemplateKeys(raw contracts.RawJSON, rec *store.TemplateRecord) (contracts.RawJSON, error) {
	if len(raw) == 0 {
		raw = contracts.RawJSON(`{}`)
	}
	obj, err := store.ParseOrderedObject(raw)
	if err != nil {
		return nil, templateInvalid("metadata must be an object")
	}
	id, _ := json.Marshal(rec.ID)
	version, _ := json.Marshal(strconv.FormatInt(rec.Version, 10))
	obj.Set(metaTemplateID, id)
	obj.Set(metaTemplateVersion, version)
	return obj.MarshalRaw()
}

// useTemplate makes what the latest version of a template holds in the caller's space.
// name renames the agent and the environment; model replaces the agent's model, and is
// needed when the template's is not connected here.
func (cp *ControlPlane) useTemplate(w http.ResponseWriter, r *http.Request, groupID, templateID string) {
	ctx := r.Context()
	raw, err := readBodyLimited(r)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	var req struct {
		Name          string `json:"name"`
		Model         string `json:"model"`
		FallbackModel string `json:"fallback_model"`
	}
	if len(bytes.TrimSpace(raw)) > 0 && strictJSON(raw, &req) != nil {
		writeStoreError(w, templateInvalid(`using a template takes "name", "model" and "fallback_model", all optional`))
		return
	}
	req.Name, req.Model, req.FallbackModel = strings.TrimSpace(req.Name), strings.TrimSpace(req.Model), strings.TrimSpace(req.FallbackModel)
	rec, err := cp.Templates.Get(ctx, groupID, templateID, nil)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	var doc store.TemplateDocument
	if err := json.Unmarshal(rec.Body, &doc); err != nil {
		writeStoreError(w, err)
		return
	}
	use := store.TemplateUse{}
	if use.Skills, err = templateSkillUploads(doc.Skills); err != nil {
		writeStoreError(w, err)
		return
	}
	if env := doc.Environment; env != nil {
		if err := cp.resourcesWithin(env.Config); err != nil {
			writeStoreError(w, err)
			return
		}
		if req.Name != "" {
			env.Name = req.Name
		}
		use.EnvironmentKind, env.Networking = environmentKindAndNetworking(env.Config, env.Networking)
		if env.Metadata, err = withTemplateKeys(env.Metadata, rec); err != nil {
			writeStoreError(w, err)
			return
		}
		use.Environment = env
	}
	var droppedFallback string
	if len(doc.Agent) > 0 {
		agent, dropped, err := cp.templateAgentFor(ctx, groupID, doc.Agent, rec, req.Name, req.Model, req.FallbackModel)
		droppedFallback = dropped
		if err != nil {
			writeStoreError(w, err)
			return
		}
		if err := cp.checkTemplateHarness(agent, doc.Requires); err != nil {
			writeStoreError(w, err)
			return
		}
		_ = json.Unmarshal(agent.Fields["name"], &use.AgentName)
		use.BuildAgent = func(agentID string, version int64, skills []store.TemplateSkillUsed) (contracts.RawJSON, error) {
			if len(skills) > 0 {
				pinned := make([]map[string]any, 0, len(skills))
				for _, sk := range skills {
					pinned = append(pinned, map[string]any{"type": "custom", "skill_id": sk.ID, "name": sk.Name, "version": sk.Version})
				}
				b, _ := json.Marshal(pinned)
				agent.Set("skills", b)
			}
			id, _ := json.Marshal(agentID)
			agent.Set("id", id)
			agent.Set("version", json.RawMessage(strconv.FormatInt(version, 10)))
			return agent.MarshalRaw()
		}
	}
	used, err := cp.Templates.Use(ctx, groupID, use)
	if err != nil {
		writeStoreError(w, err)
		return
	}

	out := map[string]any{
		"type":     "template_use",
		"template": map[string]any{"id": rec.ID, "name": doc.Name, "version": rec.Version},
		"skills":   append([]store.TemplateSkillUsed{}, used.Skills...),
		"build":    nil,
	}
	missing := []store.AgentCredentialNeed{}
	if used.Agent != nil {
		// The agent has no vault yet, so everything it declares is still to be entered.
		_, needs, _ := store.AgentCredentials(used.Agent.Body)
		missing = append(missing, needs...)
		out["agent"] = presentAgent(used.Agent, contracts.DialectMA)
	}
	out["missing_credentials"] = missing
	if droppedFallback != "" {
		out["dropped_fallback_model"] = droppedFallback
	}
	if used.EnvironmentID != "" {
		env, err := cp.Envs.Get(ctx, groupID, used.EnvironmentID)
		if err != nil {
			writeStoreError(w, err)
			return
		}
		out["environment"] = presentEnvironment(env)
		if used.BuildID != "" {
			out["build"] = map[string]any{"id": used.BuildID, "status": store.BuildStatusWaiting}
		}
	}
	writeJSON(w, http.StatusOK, out)
}

// checkTemplateHarness refuses to use a template whose agent would run with a harness that
// lacks what the agent needs or what the template requires.
func (cp *ControlPlane) checkTemplateHarness(agent *store.OrderedObject, requires []string) error {
	if cp.Harnesses == nil {
		return nil
	}
	var ref *contracts.HarnessRef
	_ = json.Unmarshal(agent.Fields["harness"], &ref)
	build, err := cp.Harnesses.Resolve(ref)
	if err != nil {
		return nil // A session of the agent is refused with the reason when it is created.
	}
	raw, err := agent.MarshalRaw()
	if err != nil {
		return err
	}
	needs := contracts.AgentNeeds(raw)
	for _, c := range requires {
		if !slices.Contains(needs, c) {
			needs = append(needs, c)
		}
	}
	slices.Sort(needs)
	var name string
	_ = json.Unmarshal(agent.Fields["name"], &name)
	return store.HarnessLacks(build, name, needs)
}

// templateAgentFor prepares the agent of a template for a space: its name, a model that
// is connected here, the harness it names if it is installed, and where it came from. A
// fallback model of the template's that cannot run here is left out, and its name returned.
func (cp *ControlPlane) templateAgentFor(ctx context.Context, groupID string, raw contracts.RawJSON, rec *store.TemplateRecord, name, model, fallback string) (*store.OrderedObject, string, error) {
	agent, err := store.ParseOrderedObject(raw)
	if err != nil {
		return nil, "", err
	}
	if name != "" {
		b, _ := json.Marshal(name)
		agent.Set("name", b)
	}
	if model != "" {
		b, _ := json.Marshal(map[string]string{"id": model})
		agent.Set("model", b)
	}
	modelID, err := cp.normalizeModelRef(ctx, groupID, agent, "model")
	if err != nil {
		if model != "" || cp.Models == nil {
			return nil, "", err
		}
		// The template's own model is not here: say which ones are.
		var theirs struct{ ID string }
		_ = json.Unmarshal(agent.Fields["model"], &theirs)
		list, lErr := cp.Models.List(ctx, groupID)
		if lErr != nil {
			return nil, "", lErr
		}
		var names []string
		for _, v := range list {
			if v.Enabled {
				names = append(names, v.ModelAlias)
			}
		}
		if len(names) == 0 {
			return nil, "", templateInvalid("the template's model %q is not connected here, and no other model is. An administrator connects one under Model Configs", theirs.ID)
		}
		return nil, "", templateInvalid(`the template's model %q is not connected here. Choose one with "model": %s`, theirs.ID, strings.Join(names, ", "))
	}
	var dropped string
	if fallback != "" {
		b, _ := json.Marshal(map[string]string{"id": fallback})
		agent.Set("fallback_model", b)
	} else if theirs, err := cp.normalizeModelRef(ctx, groupID, agent, "fallback_model"); err != nil || (theirs != "" && theirs == modelID) {
		var ref struct{ ID string }
		_ = json.Unmarshal(agent.Fields["fallback_model"], &ref)
		dropped = ref.ID
		agent.Delete("fallback_model")
	}
	if err := cp.normalizeAgentModelField(ctx, groupID, agent); err != nil {
		return nil, "", err
	}
	if err := cp.checkAgentHarness(ctx, groupID, agent, true); err != nil {
		return nil, "", err
	}
	meta, err := withTemplateKeys(agent.Fields["metadata"], rec)
	if err != nil {
		return nil, "", err
	}
	agent.Set("metadata", meta)
	return agent, dropped, nil
}
