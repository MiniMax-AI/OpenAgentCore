package sandbox

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"

	"github.com/MiniMax-AI/OpenAgentCore/internal/contracts"
)

// EnvImageRequest asks for the image of one environment's software.
type EnvImageRequest struct {
	EnvironmentID string
	// BuildID names the build in the image's last layer, so that the check of the installed
	// packages runs and prints in every build. Empty when a sandbox start only needs the
	// image to be there.
	BuildID string
	// BaseImage is what the environment starts from when it names no image of its own.
	BaseImage string
	Spec      contracts.EnvironmentBuildSpec
}

// EnvImage is a built image on the provider's host.
type EnvImage struct {
	Ref    string `json:"image"`
	ID     string `json:"image_id"`
	Base   string `json:"base_image"`
	Digest string `json:"digest"`
}

// EnvironmentImageBuilder is implemented by a provider that can keep an environment's
// software as an image, so that it is installed once and every sandbox starts with it.
type EnvironmentImageBuilder interface {
	// BuildEnvironmentImage returns the image for req, building it when the host does not
	// have it or the spec says force. What a person should read goes to log. A step that
	// fails is an *EnvBuildError.
	BuildEnvironmentImage(ctx context.Context, req EnvImageRequest, log io.Writer) (*EnvImage, error)
}

// EnvironmentImageFinder is implemented by a provider whose sandboxes install an
// environment's software at start unless they start from what a build of the environment
// kept. FindEnvironmentImage returns that, or "" when there is none; it builds nothing.
type EnvironmentImageFinder interface {
	FindEnvironmentImage(ctx context.Context, req EnvImageRequest) (string, error)
}

var _ EnvironmentImageBuilder = (*DockerProvider)(nil)

const (
	dockerEnvLabel       = "oac.env_id"
	dockerEnvDigestLabel = "oac.env_digest"
)

// envImageRef names an environment's image by the environment and by what is installed:
// an unchanged environment finds its image again, a changed one gets another.
func (p *DockerProvider) envImageRef(envID, digest string) string {
	return fmt.Sprintf("oac-env/%s/%s:%s", sanitizeSandboxName(p.cfg.Scope), sanitizeSandboxName(envID), digest[:16])
}

func (p *DockerProvider) imageID(ctx context.Context, ref string) (string, error) {
	var info struct{ Id string }
	err := p.call(ctx, http.MethodGet, "/images/"+ref+"/json", nil, &info)
	if dockerStatus(err) == http.StatusNotFound {
		return "", nil
	}
	return info.Id, err
}

// BuildEnvironmentImage builds with a generated Dockerfile through the Engine's build
// endpoint. That gives a line of output per instruction and the layer cache for free: an
// environment that gains one npm package reuses the apt layer below it. Running the steps
// in a container and committing it would need both written here.
func (p *DockerProvider) BuildEnvironmentImage(ctx context.Context, req EnvImageRequest, log io.Writer) (*EnvImage, error) {
	base := strings.TrimSpace(req.Spec.FromImage)
	if base == "" {
		base = strings.TrimSpace(req.BaseImage)
	}
	if base == "" {
		base = p.cfg.DefaultImage
	}
	plan := EnvPlan(req.Spec)
	img := &EnvImage{Base: base, Digest: EnvDigest(base, plan)}
	img.Ref = p.envImageRef(req.EnvironmentID, img.Digest)

	if !req.Spec.Force {
		id, err := p.imageID(ctx, img.Ref)
		if err != nil {
			return nil, fmt.Errorf("look up image %s: %w", img.Ref, err)
		}
		if id != "" {
			fmt.Fprintf(log, "The image for this configuration is already built: %s\n", img.Ref)
			img.ID = id
			return img, nil
		}
	}

	var ctxTar bytes.Buffer
	dockerfile := envDockerfile(base, p.cfg.Scope, plan, req.BuildID)
	if err := writeDockerTar(&ctxTar, []dockerTarEntry{{
		hdr:  tar.Header{Name: "Dockerfile", Mode: 0o644, Size: int64(len(dockerfile)), Typeflag: tar.TypeReg},
		data: []byte(dockerfile),
	}}); err != nil {
		return nil, err
	}
	labels, _ := json.Marshal(map[string]string{dockerEnvLabel: req.EnvironmentID, dockerEnvDigestLabel: img.Digest})
	q := url.Values{"t": {img.Ref}, "labels": {string(labels)}, "rm": {"1"}, "forcerm": {"1"}}
	if req.Spec.Force {
		q.Set("nocache", "1")
	}
	resp, err := p.send(ctx, http.MethodPost, "/build?"+q.Encode(), &ctxTar)
	if err != nil {
		return nil, &EnvBuildError{Message: err.Error()}
	}
	defer resp.Body.Close()
	fmt.Fprintf(log, "==> image %s\n", base)
	if err := readDockerBuild(resp.Body, plan, log); err != nil {
		return nil, err
	}
	if img.ID, err = p.imageID(ctx, img.Ref); err != nil || img.ID == "" {
		return nil, fmt.Errorf("the build ended without image %s: %v", img.Ref, err)
	}
	fmt.Fprintf(log, "==> built %s\n", img.Ref)
	return img, nil
}

var dockerBuildStepPattern = regexp.MustCompile(`^Step (\d+)/\d+ : `)

// dockerBuilderLine reports whether a line is the builder's own account of what it does,
// not something a step printed.
func dockerBuilderLine(s string) bool {
	s = strings.TrimSpace(s)
	for _, prefix := range []string{"---> ", "Removing intermediate container ", "Removed intermediate container ", "Successfully built ", "Successfully tagged "} {
		if strings.HasPrefix(s, prefix) {
			return true
		}
	}
	return false
}

// readDockerBuild turns the Engine's build stream into the log a person reads: a marker
// per step of the plan, what the step printed as plain text, and nothing of the builder's
// bookkeeping. A failed instruction ends the stream with an error message, not with an
// HTTP status.
func readDockerBuild(body io.Reader, plan []EnvStep, log io.Writer) error {
	steps := newEnvStepLog(plan)
	var pending string
	// The instructions before the plan's own print nothing a person needs.
	inPlan := false
	line := func(s string) {
		s = envLogLine(s)
		if m := dockerBuildStepPattern.FindStringSubmatch(s); m != nil {
			n, _ := strconv.Atoi(m[1])
			i := n - 1 - envDockerfilePreamble
			if inPlan = i >= 0 && i < len(plan); inPlan {
				steps.start(i)
				fmt.Fprintln(log, envMarker(i, len(plan), plan[i]))
			}
			return
		}
		switch {
		case strings.TrimSpace(s) == "":
		case strings.TrimSpace(s) == "---> Using cache":
			if inPlan {
				fmt.Fprintln(log, "(cached)")
			}
		case dockerBuilderLine(s):
		default:
			steps.line(s)
			fmt.Fprintln(log, s)
		}
	}
	dec := json.NewDecoder(body)
	for {
		var msg struct {
			Stream   string          `json:"stream"`
			Status   string          `json:"status"`
			Progress json.RawMessage `json:"progressDetail"`
			ID       string          `json:"id"`
			Error    string          `json:"error"`
		}
		if err := dec.Decode(&msg); err == io.EOF {
			return nil
		} else if err != nil {
			return fmt.Errorf("read the build output: %w", err)
		}
		if msg.Error != "" {
			if pending != "" {
				line(pending)
			}
			return steps.fail(msg.Error)
		}
		// Pulling the base image reports every layer many times; the lines without a
		// layer say what happened.
		if msg.Status != "" && msg.ID == "" {
			fmt.Fprintln(log, msg.Status)
		}
		// The builder's own lines are messages of their own. One that follows output
		// without a line end starts a new line all the same.
		if pending != "" && (dockerBuilderLine(envLogLine(msg.Stream)) || dockerBuildStepPattern.MatchString(msg.Stream)) {
			line(pending)
			pending = ""
		}
		pending += msg.Stream
		for {
			i := strings.IndexByte(pending, '\n')
			if i < 0 {
				break
			}
			line(pending[:i])
			pending = pending[i+1:]
		}
	}
}
