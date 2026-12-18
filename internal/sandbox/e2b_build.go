package sandbox

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/MiniMax-AI/OpenAgentCore/internal/contracts"
)

// On E2B an environment's software is a template of its own. A build asks the service to
// make it from the installation's template with the plan's script as its one step, and a
// new sandbox of the environment starts from it. The script marks what it installed, so a
// sandbox that did not start from the template, because it was made before the build or
// moved from another installation, installs the software when it starts, and one that did
// installs nothing.

var (
	_ EnvironmentImageBuilder = (*E2BProvider)(nil)
	_ EnvironmentImageFinder  = (*E2BProvider)(nil)
)

// e2bBuildPoll is how often a template build is asked how it is going.
var e2bBuildPoll = 2 * time.Second

type e2bTemplate struct {
	TemplateID string `json:"templateID"`
	Builds     []struct {
		BuildID  string `json:"buildID"`
		Status   string `json:"status"`
		CPUCount int    `json:"cpuCount"`
		MemoryMB int    `json:"memoryMB"`
	} `json:"builds"`
}

// build is the template's latest build, or its zero value.
func (t *e2bTemplate) build() (id, status string) {
	if t == nil || len(t.Builds) == 0 {
		return "", ""
	}
	return t.Builds[0].BuildID, t.Builds[0].Status
}

type e2bBuildStep struct {
	Type string   `json:"type"`
	Args []string `json:"args"`
}

// envTemplatePrefix starts the names of the scope's environment templates. A sanitized
// scope has no underscore, so no other scope's names start the same.
func (p *E2BProvider) envTemplatePrefix() string {
	return "oac-env-" + sanitizeSandboxName(p.cfg.Scope) + "_"
}

// envTemplateName names an environment's template by the installation, the environment
// and what is installed, as envImageRef names a Docker image.
func (p *E2BProvider) envTemplateName(envID, digest string) string {
	name := p.envTemplatePrefix() + sanitizeSandboxName(envID)
	return name[:min(len(name), 108)] + "-" + digest[:16]
}

// template looks a template up by name, or by ID on a service that has no aliases. It is
// nil when there is none.
func (p *E2BProvider) template(ctx context.Context, ref string) (*e2bTemplate, error) {
	var alias struct {
		TemplateID string `json:"templateID"`
	}
	_, err := p.api(ctx, http.MethodGet, "/templates/aliases/"+url.PathEscape(ref), nil, &alias)
	switch st := e2bStatus(err); {
	case err == nil:
		ref = alias.TemplateID
	case st != http.StatusNotFound && st != http.StatusMethodNotAllowed:
		return nil, err
	}
	var t e2bTemplate
	_, err = p.api(ctx, http.MethodGet, "/templates/"+url.PathEscape(ref), nil, &t)
	if e2bStatus(err) == http.StatusNotFound {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	t.TemplateID = ref
	return &t, nil
}

// FindEnvironmentImage is the template a build of req made, when it is ready.
func (p *E2BProvider) FindEnvironmentImage(ctx context.Context, req EnvImageRequest) (string, error) {
	if req.Spec.FromImage != "" {
		return "", nil
	}
	t, err := p.template(ctx, p.envTemplateName(req.EnvironmentID, EnvDigest(req.BaseImage, EnvPlan(req.Spec))))
	if _, status := t.build(); err != nil || status != "ready" {
		return "", err
	}
	return t.TemplateID, nil
}

// BuildEnvironmentImage makes the environment's template, unless it is there and the spec
// does not say force. The service keeps no output of a build that works, so what the
// build found is read again in a sandbox of the new template.
func (p *E2BProvider) BuildEnvironmentImage(ctx context.Context, req EnvImageRequest, log io.Writer) (*EnvImage, error) {
	if req.Spec.FromImage != "" {
		return nil, &EnvBuildError{Step: "base", Message: "An e2b sandbox does not start from an image named by the environment. Remove the base image from this environment."}
	}
	base := cmp.Or(req.BaseImage, p.cfg.Template)
	plan := EnvPlan(req.Spec)
	digest := EnvDigest(req.BaseImage, plan)
	name := p.envTemplateName(req.EnvironmentID, digest)
	t, err := p.template(ctx, name)
	if err != nil {
		return nil, err
	}
	if t != nil && req.Spec.Force {
		if err := p.deleteTemplate(ctx, t.TemplateID); err != nil {
			return nil, err
		}
		t = nil
	}
	img := &EnvImage{Base: base, Digest: digest}
	if img.ID, _ = t.build(); t != nil {
		img.Ref = t.TemplateID
	}
	err = RunEnvScript(plan, EnvScript(plan, digest), log, func(script string, out io.Writer) (int, error) {
		switch _, status := t.build(); status {
		case "ready":
			fmt.Fprintf(log, "The template %s has this software.\n", name)
			return 0, nil
		case "", "error":
			var err error
			if img.Ref, img.ID, err = p.startTemplateBuild(ctx, name, base, script); err != nil {
				return 0, err
			}
			fmt.Fprintf(log, "Building the template %s from %s.\n", name, base)
		}
		reason, err := p.waitTemplateBuild(ctx, img.Ref, img.ID)
		if err != nil || reason == "" {
			return 0, err
		}
		// The service reports a step that failed with what it wrote to stderr, which is
		// where the script writes. The next build of the name makes a new template.
		dctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
		defer cancel()
		_ = p.deleteTemplate(dctx, img.Ref)
		code := 1
		if head, rest, ok := strings.Cut(reason, "stderr: "); ok {
			reason = rest
			if i := strings.LastIndex(head, "status "); i >= 0 {
				code, _ = strconv.Atoi(strings.TrimRight(head[i+len("status "):], "; "))
			}
		}
		fmt.Fprintln(out, reason)
		return max(code, 1), nil
	})
	if err != nil {
		return nil, err
	}
	return img, p.checkTemplate(ctx, img.Ref, plan, log)
}

// startTemplateBuild asks for a template named name, at the size of base, that runs
// script on base. Another dispatcher may have asked first: the service then gives the
// same template, whose build is already running.
func (p *E2BProvider) startTemplateBuild(ctx context.Context, name, base, script string) (id, buildID string, err error) {
	from, err := p.template(ctx, base)
	if err == nil && from == nil {
		err = fmt.Errorf("the template %s was not found", base)
	}
	if err != nil {
		return "", "", err
	}
	// A build from a template keeps its size.
	var size struct{ cpu, mem int }
	for _, b := range from.Builds {
		if b.Status == "ready" {
			size.cpu, size.mem = b.CPUCount, b.MemoryMB
			break
		}
	}
	var made struct {
		TemplateID string `json:"templateID"`
		BuildID    string `json:"buildID"`
	}
	if _, err := p.api(ctx, http.MethodPost, "/v3/templates", map[string]any{
		"name": name, "cpuCount": size.cpu, "memoryMB": size.mem,
	}, &made); err != nil {
		return "", "", fmt.Errorf("ask for the template %s: %w", name, err)
	}
	_, err = p.api(ctx, http.MethodPost, "/v2/templates/"+url.PathEscape(made.TemplateID)+"/builds/"+url.PathEscape(made.BuildID), map[string]any{
		"fromTemplate": base,
		"steps":        []e2bBuildStep{{Type: "RUN", Args: []string{"/bin/sh -c " + shellQuote(script) + " 1>&2"}}},
	}, nil)
	if e2bStatus(err) == http.StatusBadRequest {
		if t, tErr := p.template(ctx, made.TemplateID); tErr == nil {
			if _, status := t.build(); status == "building" || status == "ready" {
				err = nil
			}
		}
	}
	if err != nil {
		return "", "", fmt.Errorf("start the build of the template %s: %w", name, err)
	}
	return made.TemplateID, made.BuildID, nil
}

// waitTemplateBuild waits for a template build to end. reason is why it failed, and empty
// when it is ready.
func (p *E2BProvider) waitTemplateBuild(ctx context.Context, id, buildID string) (reason string, err error) {
	for {
		var st struct {
			Status string `json:"status"`
			Reason struct {
				Message string `json:"message"`
			} `json:"reason"`
		}
		_, err := p.api(ctx, http.MethodGet, "/templates/"+url.PathEscape(id)+"/builds/"+url.PathEscape(buildID)+"/status", nil, &st)
		switch {
		case err != nil:
			return "", fmt.Errorf("the build of the template %s: %w", id, err)
		case st.Status == "ready":
			return "", nil
		case st.Status == "error":
			return cmp.Or(strings.TrimSpace(st.Reason.Message), "the build failed"), nil
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(e2bBuildPoll):
		}
	}
}

func (p *E2BProvider) deleteTemplate(ctx context.Context, id string) error {
	_, err := p.api(ctx, http.MethodDelete, "/templates/"+url.PathEscape(id), nil, nil)
	if e2bStatus(err) == http.StatusNotFound {
		return nil
	}
	return err
}

// checkTemplate writes to log what the plan's verify step finds in a sandbox of the
// template. The sandbox is no session's and is killed afterwards; the service ends it
// on its own if this process does not.
func (p *E2BProvider) checkTemplate(ctx context.Context, id string, plan []EnvStep, log io.Writer) error {
	var sb e2bSandbox
	if _, err := p.api(ctx, http.MethodPost, "/sandboxes", map[string]any{
		"templateID": id, "timeout": 120, "autoPause": false,
		"metadata": map[string]string{dockerScopeLabel: p.cfg.Scope},
	}, &sb); err != nil {
		return fmt.Errorf("start a sandbox of the template %s: %w", id, err)
	}
	defer func() {
		kctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
		defer cancel()
		_ = p.kill(kctx, sb.ID)
	}()
	h, err := p.exec(ctx, sb, contracts.ExecStreamSpec{Cmd: "sh", Args: []string{"-c", EnvCheckScript(plan)}, Cwd: "/"}, log, log)
	if err != nil {
		return err
	}
	defer h.Close()
	if code, err := h.Wait(ctx); err != nil || code != 0 {
		return errors.Join(err, fmt.Errorf("the check in a sandbox of the template %s exited with status %d", id, code))
	}
	return nil
}
