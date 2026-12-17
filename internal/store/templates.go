package store

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/MiniMax-AI/OpenAgentCore/internal/contracts"
)

// TemplateDocument is a working setup, saved so that someone else can make their own copy
// of it: an agent, the environment it runs in, and the skills the agent names, each as its
// definition without ids. What the agent must be given to sign in somewhere is its own
// credentials declaration; a template holds no value, no vault and no id of the space it
// was saved in.
type TemplateDocument struct {
	Name        string               `json:"name"`
	Description string               `json:"description,omitempty"`
	Icon        string               `json:"icon,omitempty"`
	Tags        []string             `json:"tags,omitempty"`
	Examples    []string             `json:"examples,omitempty"`
	Author      string               `json:"author,omitempty"`
	Agent       contracts.RawJSON    `json:"agent,omitempty"`
	Environment *TemplateEnvironment `json:"environment,omitempty"`
	Skills      []TemplateSkill      `json:"skills,omitempty"`
	// Requires names capabilities a harness must have to run the agent, beyond those the
	// agent's definition implies.
	Requires []string `json:"requires,omitempty"`
}

// TemplateEnvironment is an environment as a create request states it.
type TemplateEnvironment struct {
	Name        string            `json:"name"`
	Description string            `json:"description,omitempty"`
	Config      contracts.RawJSON `json:"config,omitempty"`
	Networking  contracts.RawJSON `json:"networking,omitempty"`
	Metadata    contracts.RawJSON `json:"metadata,omitempty"`
}

// TemplateSkill is a skill by name with its files. The list of templates leaves Files out.
type TemplateSkill struct {
	Name        string              `json:"name"`
	DisplayName string              `json:"display_name,omitempty"`
	Files       []TemplateSkillFile `json:"files,omitempty"`
}

// TemplateSkillFile is one file of a skill, its path below the skill's directory. Text is
// in Content; a file that is not UTF-8 text is in ContentBase64.
type TemplateSkillFile struct {
	Path          string  `json:"path"`
	Content       *string `json:"content,omitempty"`
	ContentBase64 string  `json:"content_base64,omitempty"`
}

// Marshal writes the document as it is stored and exported.
func (d *TemplateDocument) Marshal() (contracts.RawJSON, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(d); err != nil {
		return nil, err
	}
	return contracts.RawJSON(bytes.TrimSpace(buf.Bytes())), nil
}

// TemplateRecord is a template at one of its versions: Version and Body are that version,
// and UpdatedAt is when it was made.
type TemplateRecord struct {
	ID            string
	GroupID       string
	LatestVersion int64
	Version       int64
	PublishedAt   *int64
	CreatedAt     int64
	UpdatedAt     int64
	Body          contracts.RawJSON
}

// TemplateStore keeps templates. A template belongs to the space that saved it; a published
// one is read and used by every space, and changed by administrators only.
type TemplateStore struct {
	db     *sql.DB
	agents *MySQLAgentRegistry
	skills *MySQLSkillRegistry
	envs   *EnvironmentStore
	clock  func() int64
}

func NewTemplateStore(db *sql.DB, agents *MySQLAgentRegistry, skills *MySQLSkillRegistry, envs *EnvironmentStore, clock func() int64) *TemplateStore {
	return &TemplateStore{db: db, agents: agents, skills: skills, envs: envs, clock: clock}
}

func (s *TemplateStore) nowMs(ctx context.Context) (int64, error) {
	if s.clock != nil {
		return s.clock(), nil
	}
	return queryDBNowMs(ctx, s.db)
}

// Every read is of what the space may see: its own templates and the published ones.
const templateVisible = `(t.group_id = ? OR t.published_at IS NOT NULL)`

func scanTemplate(row interface{ Scan(...any) error }) (*TemplateRecord, error) {
	var rec TemplateRecord
	var published sql.NullInt64
	var body string
	if err := row.Scan(&rec.ID, &rec.GroupID, &rec.LatestVersion, &published, &rec.CreatedAt, &rec.UpdatedAt, &rec.Version, &body); err != nil {
		return nil, err
	}
	if published.Valid {
		rec.PublishedAt = &published.Int64
	}
	rec.Body = contracts.RawJSON(body)
	return &rec, nil
}

// Create saves a new template at version 1.
func (s *TemplateStore) Create(ctx context.Context, groupID, name string, body contracts.RawJSON) (*TemplateRecord, error) {
	groupID = normGroup(groupID)
	now, err := s.nowMs(ctx)
	if err != nil {
		return nil, err
	}
	id := newRandomID("tmpl")
	if err := withTx(ctx, s.db, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO templates (template_id, group_id, name, latest_version, created_at, updated_at) VALUES (?, ?, ?, 1, ?, ?)`,
			id, groupID, name, now, now,
		); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx,
			`INSERT INTO template_versions (template_id, version, body, created_at) VALUES (?, 1, ?, ?)`,
			id, string(body), now,
		)
		return err
	}); err != nil {
		return nil, err
	}
	return s.Get(ctx, groupID, id, nil)
}

// Get reads a template the space may see, at a version or at its latest.
func (s *TemplateStore) Get(ctx context.Context, groupID, id string, version *int64) (*TemplateRecord, error) {
	return s.get(ctx, s.db, normGroup(groupID), id, version, "")
}

func (s *TemplateStore) get(ctx context.Context, q queryRunner, groupID, id string, version *int64, lock string) (*TemplateRecord, error) {
	query := `SELECT t.template_id, t.group_id, t.latest_version, t.published_at, t.created_at, v.created_at, v.version, v.body
	          FROM templates t JOIN template_versions v ON v.template_id = t.template_id AND v.version = `
	args := []any{}
	if version != nil {
		query += `?`
		args = append(args, *version)
	} else {
		query += `t.latest_version`
	}
	rec, err := scanTemplate(q.QueryRowContext(ctx, query+` WHERE t.template_id = ? AND `+templateVisible+lock, append(args, id, groupID)...))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, &ResourceNotFoundError{Kind: "template", ID: id}
	}
	return rec, err
}

// List returns the templates a space may see, the latest version of each, the last
// changed first. page is the cursor a previous call returned.
func (s *TemplateStore) List(ctx context.Context, groupID string, limit int, page string) ([]TemplateRecord, string, error) {
	if limit <= 0 || limit > 100 {
		limit = 20
	}
	at, after, err := decodePageCursor(page)
	if err != nil {
		return nil, "", err
	}
	query := `SELECT t.template_id, t.group_id, t.latest_version, t.published_at, t.created_at, t.updated_at, v.version, v.body
	          FROM templates t JOIN template_versions v ON v.template_id = t.template_id AND v.version = t.latest_version
	          WHERE ` + templateVisible
	args := []any{normGroup(groupID)}
	if after != "" {
		query += ` AND (t.updated_at < ? OR (t.updated_at = ? AND t.template_id < ?))`
		args = append(args, at, at, after)
	}
	rows, err := s.db.QueryContext(ctx, query+` ORDER BY t.updated_at DESC, t.template_id DESC LIMIT ?`, append(args, limit+1)...)
	if err != nil {
		return nil, "", err
	}
	defer rows.Close()
	var out []TemplateRecord
	for rows.Next() {
		rec, err := scanTemplate(rows)
		if err != nil {
			return nil, "", err
		}
		out = append(out, *rec)
	}
	if err := rows.Err(); err != nil {
		return nil, "", err
	}
	next := ""
	if len(out) > limit {
		out = out[:limit]
		next = encodePageCursor(out[limit-1].UpdatedAt, out[limit-1].ID)
	}
	return out, next, nil
}

// ListVersions returns the versions of a template, newest first.
func (s *TemplateStore) ListVersions(ctx context.Context, groupID, id string, limit int, page string) ([]TemplateRecord, string, error) {
	head, err := s.Get(ctx, groupID, id, nil)
	if err != nil {
		return nil, "", err
	}
	if limit <= 0 || limit > 100 {
		limit = 20
	}
	before := head.LatestVersion + 1
	if p := strings.TrimSpace(page); p != "" {
		if before, err = strconv.ParseInt(p, 10, 64); err != nil {
			return nil, "", &InvalidCursorError{Message: "invalid template version page cursor"}
		}
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT version, body, created_at FROM template_versions WHERE template_id = ? AND version < ? ORDER BY version DESC LIMIT ?`,
		id, before, limit+1,
	)
	if err != nil {
		return nil, "", err
	}
	defer rows.Close()
	var out []TemplateRecord
	for rows.Next() {
		rec := *head
		var body string
		if err := rows.Scan(&rec.Version, &body, &rec.UpdatedAt); err != nil {
			return nil, "", err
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

// lockForChange reads a template the caller is about to change, and refuses when it is
// not theirs to change: a published template is an administrator's, any other belongs to
// its space.
func (s *TemplateStore) lockForChange(ctx context.Context, tx *sql.Tx, groupID string, admin bool, id string) (*TemplateRecord, error) {
	rec, err := s.get(ctx, tx, groupID, id, nil, ` FOR UPDATE`)
	if err != nil {
		return nil, err
	}
	if rec.PublishedAt != nil && !admin {
		return nil, &PermissionError{Message: "Only an administrator can change or delete a published template. Ask the administrator of this installation."}
	}
	return rec, nil
}

// Update saves a new version: build is given the latest one and returns the name and the
// document of the next.
func (s *TemplateStore) Update(ctx context.Context, groupID string, admin bool, id string, build func(cur *TemplateRecord) (string, contracts.RawJSON, error)) (*TemplateRecord, error) {
	groupID = normGroup(groupID)
	now, err := s.nowMs(ctx)
	if err != nil {
		return nil, err
	}
	if err := withTx(ctx, s.db, func(tx *sql.Tx) error {
		cur, err := s.lockForChange(ctx, tx, groupID, admin, id)
		if err != nil {
			return err
		}
		name, body, err := build(cur)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO template_versions (template_id, version, body, created_at) VALUES (?, ?, ?, ?)`,
			id, cur.LatestVersion+1, string(body), now,
		); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx,
			`UPDATE templates SET name = ?, latest_version = ?, updated_at = ? WHERE template_id = ?`,
			name, cur.LatestVersion+1, now, id,
		)
		return err
	}); err != nil {
		return nil, err
	}
	return s.Get(ctx, groupID, id, nil)
}

// Delete removes a template and its versions. What was made from it stays.
func (s *TemplateStore) Delete(ctx context.Context, groupID string, admin bool, id string) error {
	groupID = normGroup(groupID)
	return withTx(ctx, s.db, func(tx *sql.Tx) error {
		if _, err := s.lockForChange(ctx, tx, groupID, admin, id); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM template_versions WHERE template_id = ?`, id); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `DELETE FROM templates WHERE template_id = ?`, id)
		return err
	})
}

// SetPublished shows a template to every space, or to its own space only again. The caller
// has checked that an administrator asks.
func (s *TemplateStore) SetPublished(ctx context.Context, groupID, id string, published bool) (*TemplateRecord, error) {
	groupID = normGroup(groupID)
	now, err := s.nowMs(ctx)
	if err != nil {
		return nil, err
	}
	rec, err := s.Get(ctx, groupID, id, nil)
	if err != nil {
		return nil, err
	}
	if published && rec.PublishedAt == nil {
		rec.PublishedAt = &now
		_, err = s.db.ExecContext(ctx, `UPDATE templates SET published_at = ? WHERE template_id = ?`, now, id)
	} else if !published {
		rec.PublishedAt = nil
		_, err = s.db.ExecContext(ctx, `UPDATE templates SET published_at = NULL WHERE template_id = ?`, id)
	}
	return rec, err
}

// TemplateUse is what using a template makes in a space. A part that is not there is left
// empty: no agent without BuildAgent, no environment without Environment.
type TemplateUse struct {
	Skills []TemplateSkillUpload
	// Environment is the environment to create, its name already the one to use.
	Environment     *TemplateEnvironment
	EnvironmentKind string
	AgentName       string
	// BuildAgent returns the agent's snapshot, given its id and the skills as they are now
	// in the space.
	BuildAgent func(agentID string, version int64, skills []TemplateSkillUsed) (contracts.RawJSON, error)
}

// TemplateSkillUpload is a skill of a template as an upload: every path under one
// directory, named after the skill.
type TemplateSkillUpload struct {
	Name        string
	DisplayName string
	Files       []SkillUploadFile
}

// TemplateSkillUsed says which skill of the space stands for a skill of the template, and
// how it came to: "created", a "new_version" of one with other content, or "reused".
type TemplateSkillUsed struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	Version string `json:"version"`
	Action  string `json:"action"`
}

// TemplateUsed is what Use made.
type TemplateUsed struct {
	Skills        []TemplateSkillUsed
	EnvironmentID string
	BuildID       string
	Agent         *AgentHeadRecord
}

// Use makes a template's skills, environment and agent in a space, in that order and in
// one transaction: when any of them is refused, none is made. A name another agent or
// environment of the space has is refused.
func (s *TemplateStore) Use(ctx context.Context, groupID string, use TemplateUse) (*TemplateUsed, error) {
	groupID = normGroup(groupID)
	now, err := s.nowMs(ctx)
	if err != nil {
		return nil, err
	}
	used := &TemplateUsed{}
	var outIDs []int64
	if err := withTx(ctx, s.db, func(tx *sql.Tx) error {
		if use.BuildAgent != nil {
			if err := nameFreeTx(ctx, tx, "agent", `SELECT agent_id FROM agent_heads WHERE group_id = ? AND name = ? AND archived_at IS NULL LIMIT 1`, groupID, use.AgentName); err != nil {
				return err
			}
		}
		if use.Environment != nil {
			if err := nameFreeTx(ctx, tx, "environment", `SELECT env_id FROM environments WHERE group_id = ? AND name = ? AND archived_at IS NULL LIMIT 1`, groupID, use.Environment.Name); err != nil {
				return err
			}
		}
		for _, sk := range use.Skills {
			one, err := s.useSkillTx(ctx, tx, groupID, sk, now, &outIDs)
			if err != nil {
				return err
			}
			used.Skills = append(used.Skills, *one)
		}
		if env := use.Environment; env != nil {
			id, err := s.envs.createTx(ctx, tx, groupID, env.Name, env.Description, use.EnvironmentKind, env.Config, env.Networking, env.Metadata, now, &outIDs)
			if err != nil {
				return err
			}
			used.EnvironmentID = id
			// As when an environment is saved: listing software starts its build.
			if contracts.EnvironmentBuildSpecFromConfig(env.Config).HasSoftware() {
				if used.BuildID, err = createBuildTx(ctx, tx, groupID, id, false, now); err != nil {
					return err
				}
			}
		}
		if use.BuildAgent != nil {
			agent, err := s.agents.createOrUpdateAgentTx(ctx, tx, groupID, "", nil, func(agentID string, version int64) (contracts.RawJSON, error) {
				return use.BuildAgent(agentID, version, used.Skills)
			}, now, &outIDs)
			if err != nil {
				return err
			}
			used.Agent = agent
		}
		return nil
	}); err != nil {
		return nil, err
	}
	// The stores share one outbox, when there is one.
	for _, o := range []*OutboxStore{s.agents.outbox, s.envs.outbox, s.skills.outbox} {
		if o != nil && len(outIDs) > 0 {
			o.Notify(outIDs...)
			break
		}
	}
	return used, nil
}

func nameFreeTx(ctx context.Context, tx *sql.Tx, kind, query, groupID, name string) error {
	var id string
	err := tx.QueryRowContext(ctx, query, groupID, name).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	return &ConflictError{Message: fmt.Sprintf("An %s named %q is already in this space (%s). Pass another name.", kind, name, id)}
}

// useSkillTx gives the space the skill: a new skill when it has none of that name, a new
// version when its latest version has other files, and nothing when they are the same.
func (s *TemplateStore) useSkillTx(ctx context.Context, tx *sql.Tx, groupID string, sk TemplateSkillUpload, now int64, outIDs *[]int64) (*TemplateSkillUsed, error) {
	var id, latest string
	err := tx.QueryRowContext(ctx,
		`SELECT skill_id, latest_version FROM skill_heads WHERE group_id = ? AND name = ? AND active_guard = '' AND deleted_at IS NULL FOR UPDATE`,
		groupID, sk.Name,
	).Scan(&id, &latest)
	if errors.Is(err, sql.ErrNoRows) {
		if id, err = s.skills.createCustomSkillTx(ctx, tx, groupID, sk.DisplayName, sk.Files, now, outIDs); err != nil {
			return nil, err
		}
		return &TemplateSkillUsed{ID: id, Name: sk.Name, Version: "1", Action: "created"}, nil
	}
	if err != nil {
		return nil, err
	}
	have, err := s.skills.LoadSkillMountBundleTx(ctx, tx, groupID, id, latest)
	if err != nil {
		return nil, err
	}
	_, _, _, _, want, err := ParseUploadedSkillFiles(sk.DisplayName, sk.Files)
	if err != nil {
		return nil, err
	}
	same := have != nil && len(have.Files) == len(want)
	for i := 0; same && i < len(want); i++ {
		same = have.Files[i].RelPath == want[i].RelPath && bytes.Equal(have.Files[i].Content, want[i].Content)
	}
	if same {
		return &TemplateSkillUsed{ID: id, Name: sk.Name, Version: latest, Action: "reused"}, nil
	}
	version, err := s.skills.createSkillVersionTx(ctx, tx, groupID, id, sk.Files, now, outIDs)
	if err != nil {
		return nil, err
	}
	return &TemplateSkillUsed{ID: id, Name: sk.Name, Version: version, Action: "new_version"}, nil
}

// AgentSubagentIDs returns the other agents an agent's multiagent block names.
func AgentSubagentIDs(agent contracts.RawJSON) []string {
	refs, _, _ := extractPredefinedRefsFromRaw(agent)
	var ids []string
	for _, ref := range refs {
		switch r := ref.(type) {
		case string:
			ids = append(ids, r)
		case map[string]any:
			if id, _ := r["id"].(string); r["type"] != "self" {
				ids = append(ids, id)
			}
		}
	}
	return ids
}
