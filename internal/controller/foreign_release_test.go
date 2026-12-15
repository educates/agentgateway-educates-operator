package controller

import (
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// Who installed agentgateway's CRDs decides whether a failed install is this
// operator's own trouble or somebody else's gateway in the way.
func TestForeignRelease(t *testing.T) {
	crd := func(release, namespace string) *unstructured.Unstructured {
		u := &unstructured.Unstructured{}
		if release != "" {
			u.SetAnnotations(map[string]string{
				"meta.helm.sh/release-name":      release,
				"meta.helm.sh/release-namespace": namespace,
			})
		}
		return u
	}
	tests := []struct {
		name        string
		crd         *unstructured.Unstructured
		wantForeign bool
		wantOwner   string
	}{
		{name: "this platform's own release", crd: crd(AgentgatewayCRDsReleaseName, "agentgateway-system")},
		{name: "another release name", crd: crd("crds", "gw"), wantForeign: true, wantOwner: `"crds" in namespace "gw"`},
		{name: "the same name in another namespace", crd: crd(AgentgatewayCRDsReleaseName, "gw"), wantForeign: true, wantOwner: `"gw"`},
		{name: "no Helm annotations", crd: crd("", ""), wantForeign: true, wantOwner: "without Helm"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			owner, foreign := foreignRelease(tt.crd, "agentgateway-system")
			if foreign != tt.wantForeign || !strings.Contains(owner, tt.wantOwner) {
				t.Errorf("got %q, %v; want %q, %v", owner, foreign, tt.wantOwner, tt.wantForeign)
			}
		})
	}
}
