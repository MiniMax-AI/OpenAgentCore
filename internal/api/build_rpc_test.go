package api_test

import (
	"context"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/MiniMax-AI/OpenAgentCore/internal/api"
	"github.com/MiniMax-AI/OpenAgentCore/internal/contracts"
	"github.com/MiniMax-AI/OpenAgentCore/internal/dispatcher"
	"github.com/MiniMax-AI/OpenAgentCore/internal/store"
)

// A dispatcher in another process takes builds and reports them over the internal RPC. One
// with an edge token gets the builds of its own group's self_hosted environments and can
// report no others.
func TestBuildsReachARemoteDispatcherWithinItsScope(t *testing.T) {
	ctx := context.Background()
	db := openConsoleTestDB(t)
	es := store.NewEventStore(db, nil)
	bell := store.NewLocalDoorbell()
	sl := store.NewSessionLog(es, store.SessionLogOptions{Doorbell: bell})
	envs := store.NewEnvironmentStore(db, nil)
	builds := store.NewEnvironmentBuildStore(db, nil)
	edges := store.NewEdgeDispatcherStore(db)

	rpcSrv := api.NewRPCServer(db, es, sl, bell, store.NewMemoryPreviewChannel(), store.NewAgentRegistry(db, nil), store.NewSkillRegistry(db, nil), store.NewRunQueue(db, es, bell, store.RunQueueOptions{}), []byte("0123456789abcdef0123456789abcdef"))
	rpcSrv.EnvBuilds = builds
	rpcSrv.EdgeDispatchers = edges
	rpcSrv.InternalKey = "internal-secret-xyz"
	ts := httptest.NewServer(rpcSrv)
	defer ts.Close()

	build := func(group, kind string) string {
		t.Helper()
		env, err := envs.Create(ctx, group, kind+"-"+group, "", kind, contracts.RawJSON(`{"type":"`+kind+`","packages":{"npm":["semver"]}}`), contracts.RawJSON(`{"type":"unrestricted"}`), nil)
		if err != nil {
			t.Fatal(err)
		}
		b, err := builds.CreateBuild(ctx, group, env.EnvID, false)
		if err != nil {
			t.Fatal(err)
		}
		return b.BuildID
	}
	cloudA, selfB, selfA := build("grp_a", "cloud"), build("grp_b", "self_hosted"), build("grp_a", "self_hosted")
	// What the database holds of a build.
	stored := func(buildID string) (status, provider, ref, reason, log string) {
		t.Helper()
		if err := db.QueryRowContext(ctx, `SELECT status, provider, COALESCE(provider_ref_json, ''), COALESCE(status_reason_json, ''), logs_text FROM environment_builds WHERE build_id = ?`, buildID).
			Scan(&status, &provider, &ref, &reason, &log); err != nil {
			t.Fatal(err)
		}
		return
	}

	edgeRec, err := edges.Create(ctx, "grp_a", "edge-a", nil)
	if err != nil {
		t.Fatal(err)
	}
	edge := dispatcher.NewRemoteWorkQueue(ts.URL, edgeRec.Token, ts.Client())
	inside := dispatcher.NewRemoteWorkQueue(ts.URL, "internal-secret-xyz", ts.Client())

	// The edge dispatcher is given its group's self_hosted build, whatever scope it asks for.
	job, err := edge.ClaimBuild(ctx, "edge-1", contracts.WorkPollScope{GroupID: "grp_b", EnvironmentType: "cloud"})
	if err != nil || job == nil || job.BuildID != selfA || job.GroupID != "grp_a" || job.Spec.Packages.Npm[0] != "semver" || string(job.NetworkingJSON) != `{"type":"unrestricted"}` {
		t.Fatalf("edge claim: job=%+v err=%v", job, err)
	}
	if again, err := edge.ClaimBuild(ctx, "edge-1", contracts.WorkPollScope{}); err != nil || again != nil {
		t.Fatalf("the edge dispatcher was given a build outside its scope: %+v err=%v", again, err)
	}
	if held, err := edge.ReportBuild(ctx, contracts.EnvironmentBuildReport{BuildID: selfA, Owner: "edge-1", Log: "==> [1/3] check the image\n"}); err != nil || !held {
		t.Fatalf("edge report: held=%v err=%v", held, err)
	}

	// A dispatcher of the installation takes the others, oldest first.
	first, err := inside.ClaimBuild(ctx, "disp-1", contracts.WorkPollScope{})
	if err != nil || first == nil || first.BuildID != cloudA {
		t.Fatalf("claim: job=%+v err=%v", first, err)
	}
	second, err := inside.ClaimBuild(ctx, "disp-1", contracts.WorkPollScope{})
	if err != nil || second == nil || second.BuildID != selfB {
		t.Fatalf("second claim: job=%+v err=%v", second, err)
	}

	// With the owner's name known, an edge token still cannot report a build of another
	// group or of a cloud environment.
	for _, other := range []string{cloudA, selfB} {
		_, err := edge.ReportBuild(ctx, contracts.EnvironmentBuildReport{BuildID: other, Owner: "disp-1", Done: true, Provider: "docker"})
		if err == nil || !strings.Contains(err.Error(), "outside its group") {
			t.Fatalf("an edge token reported build %s outside its scope: %v", other, err)
		}
		if status, _, _, _, _ := stored(other); status != "building" {
			t.Fatalf("build %s after the refused report is %s", other, status)
		}
	}

	// The outcome arrives whole: status, reason, log.
	if held, err := edge.ReportBuild(ctx, contracts.EnvironmentBuildReport{BuildID: selfA, Owner: "edge-1", Log: "npm error 404\n", Done: true, Provider: "docker", FailedStep: "packages.npm", Error: "npm error 404"}); err != nil || !held {
		t.Fatalf("edge final report: held=%v err=%v", held, err)
	}
	if status, provider, _, reason, log := stored(selfA); status != "error" || provider != "docker" || !strings.Contains(reason, `"step":"packages.npm"`) || !strings.Contains(reason, `"message":"npm error 404"`) || log != "==> [1/3] check the image\nnpm error 404\n" {
		t.Fatalf("build after the edge's reports: %s %s %s %q", status, provider, reason, log)
	}
	if held, err := inside.ReportBuild(ctx, contracts.EnvironmentBuildReport{BuildID: cloudA, Owner: "disp-1", Done: true, Provider: "docker", ProviderRef: contracts.RawJSON(`{"image":"oac-env/x/y:abc"}`)}); err != nil || !held {
		t.Fatalf("final report: held=%v err=%v", held, err)
	}
	if status, _, ref, _, _ := stored(cloudA); status != "ready" || !strings.Contains(ref, `oac-env/x/y:abc`) {
		t.Fatalf("build after the report: %s %s", status, ref)
	}
	// A report for a build that has ended, or from someone who does not hold it, is not kept.
	if held, err := inside.ReportBuild(ctx, contracts.EnvironmentBuildReport{BuildID: selfB, Owner: "someone-else", Log: "late\n"}); err != nil || held {
		t.Fatalf("a report from another owner: held=%v err=%v", held, err)
	}
}
