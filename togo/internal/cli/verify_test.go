package cli

import "testing"

// Only a project that declares nothing is verified without a lock; any
// configuration, the test ones included, needs one.
func TestRunVerifyWantsALockForEveryConfiguration(t *testing.T) {
	for _, v := range []string{"GITHUB_ACTIONS", "FORGEJO_ACTIONS", "GITEA_ACTIONS"} {
		t.Setenv(v, "")
	}
	if code := RunVerify(showConfig(t, "{}")); code != 0 {
		t.Errorf("nothing declared: exit %d, want 0", code)
	}
	for _, body := range []string{
		`{"dependencies":{"platform":{"org.p:bom":"1"}}}`,
		`{"dependencies":{"compileOnly":{"org.s:servlet":"1"}}}`,
		`{"dependencies":{"runtimeOnly":{"org.d:driver":"1"}}}`,
		`{"dependencies":{"testRuntimeOnly":{"org.j:engine":"1"}}}`,
		`{"dependencies":{"testAnnotationProcessor":{"org.p:proc":"1"}}}`,
	} {
		if code := RunVerify(showConfig(t, body)); code != 1 {
			t.Errorf("%s without a lock: exit %d, want 1", body, code)
		}
	}
}
