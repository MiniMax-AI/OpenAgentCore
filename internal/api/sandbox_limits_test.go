package api_test

import (
	"reflect"
	"testing"

	"github.com/MiniMax-AI/OpenAgentCore/internal/api"
	"github.com/MiniMax-AI/OpenAgentCore/internal/contracts"
)

// An environment may give a sandbox no more than the installation does: by default what a
// sandbox has without resources, or what the operator set. More is refused where it is
// saved or made from a template, with the most there is; anyone signed in can read that.
func TestEnvironmentResourcesWithinWhatTheInstallationGives(t *testing.T) {
	for _, c := range []struct {
		name                    string
		set                     contracts.EnvironmentResources
		most                    map[string]any
		within                  map[string]any
		cpus, mem               map[string]any
		cpusRefusal, memRefusal string
	}{
		{"by default", contracts.EnvironmentResources{}, map[string]any{"cpus": float64(1), "memory_mib": float64(1024)},
			map[string]any{"cpus": 1, "memory_mib": 512}, map[string]any{"cpus": 2}, map[string]any{"memory_mib": 1536},
			"config.resources.cpus is 2, more than the 1 this installation gives a sandbox", "config.resources.memory_mib is 1536, more than the 1024 this installation gives a sandbox"},
		{"raised", contracts.EnvironmentResources{CPUs: 4, MemoryMiB: 8192}, map[string]any{"cpus": float64(4), "memory_mib": float64(8192)},
			map[string]any{"cpus": 4, "memory_mib": 8192}, map[string]any{"cpus": 5}, map[string]any{"memory_mib": 8193},
			"config.resources.cpus is 5, more than the 4 this installation gives a sandbox", "config.resources.memory_mib is 8193, more than the 8192 this installation gives a sandbox"},
	} {
		t.Run(c.name, func(t *testing.T) {
			ts := &templateSpaces{identityStack: newIdentityStack(t, func(cp *api.ControlPlane) { cp.SandboxMaxResources = c.set }), t: t}
			key := ts.userKey
			if got, _ := ts.call(key, "GET", "/v1/console/sandbox", nil, 200); !reflect.DeepEqual(got["max_resources"], c.most) {
				t.Fatalf("the most a sandbox is given: %v, want %v", got["max_resources"], c.most)
			}
			config := func(resources map[string]any) map[string]any {
				return map[string]any{"type": "cloud", "resources": resources}
			}
			env, _ := ts.call(key, "POST", "/v1/environments", map[string]any{"name": "sized", "config": config(c.within)}, 200)
			ts.refused(key, "POST", "/v1/environments", map[string]any{"name": "big", "config": config(c.cpus)}, 400, c.cpusRefusal)
			ts.refused(key, "POST", "/v1/environments/"+env["id"].(string), map[string]any{"config": config(c.mem)}, 400, c.memRefusal)
			ts.call(key, "POST", "/v1/environments/"+env["id"].(string), map[string]any{"description": "kept"}, 200)

			// A template from elsewhere is kept as it is, and refused when it is used here.
			tmpl, _ := ts.call(key, "POST", "/v1/templates", map[string]any{"name": "Big", "environment": map[string]any{"name": "big", "config": config(c.cpus)}}, 200)
			ts.refused(key, "POST", "/v1/templates/"+tmpl["id"].(string)+"/use", nil, 400, c.cpusRefusal)
			if listed := ts.list(key, "/v1/environments"); len(listed) != 1 {
				t.Fatalf("environments after the refusals: %v", listed)
			}
		})
	}
}
