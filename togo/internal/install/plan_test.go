package install

import (
	"testing"

	"github.com/nikeee/cappu/internal/packages"
)

func TestPickAddVersionNewestCompatible(t *testing.T) {
	cfg := project(t, `{}`)
	src := &fakeSource{
		name: "test",
		meta: map[packages.CoordinateString]packages.PackageMetadata{
			"org.x:y:1.0": meta("org.x:y:1.0"),
			"org.x:y:2.0": meta("org.x:y:2.0"),
		},
		versions: map[string][]string{"org.x:y": {"1.0", "2.0"}},
	}
	picked, ok, err := PickAddVersion(cfg, "implementation", "org.x:y", "", []packages.PackageSource{src}, nil)
	if err != nil || !ok {
		t.Fatalf("PickAddVersion ok=%v err=%v", ok, err)
	}
	if picked.Version != "2.0" || !picked.Compatible {
		t.Errorf("picked = %+v, want {2.0 true}", picked)
	}
}

func TestPickAddVersionRespectsSpec(t *testing.T) {
	cfg := project(t, `{}`)
	src := &fakeSource{
		name:     "test",
		meta:     map[packages.CoordinateString]packages.PackageMetadata{"org.x:y:1.5": meta("org.x:y:1.5")},
		versions: map[string][]string{"org.x:y": {"1.5", "2.0"}},
	}
	picked, ok, err := PickAddVersion(cfg, "implementation", "org.x:y", "1", []packages.PackageSource{src}, nil)
	if err != nil || !ok {
		t.Fatalf("ok=%v err=%v", ok, err)
	}
	if picked.Version != "1.5" {
		t.Errorf("picked = %+v, want version 1.5 (spec 1)", picked)
	}
}

// conflictSource has a shared `base` dependency so that lib:2.0 (which needs
// base:2.0) conflicts with a pinned base:1.0, exercising the conflict-aware pick.
func conflictSource() *fakeSource {
	return &fakeSource{
		name: "test",
		meta: map[packages.CoordinateString]packages.PackageMetadata{
			"org.x:base:1.0": meta("org.x:base:1.0"),
			"org.x:base:2.0": meta("org.x:base:2.0"),
			"org.x:lib:1.0":  meta("org.x:lib:1.0"),
			"org.x:lib:2.0":  meta("org.x:lib:2.0", "org.x:base:2.0"),
		},
		versions: map[string][]string{"org.x:lib": {"1.0", "2.0"}, "org.x:base": {"1.0", "2.0"}},
	}
}

func TestPickAddVersionFallsToCompatible(t *testing.T) {
	cfg := project(t, `{"dependencies":{"implementation":{"org.x:base":"1.0"}}}`)
	picked, ok, err := PickAddVersion(cfg, "implementation", "org.x:lib", "", []packages.PackageSource{conflictSource()}, nil)
	if err != nil || !ok {
		t.Fatalf("ok=%v err=%v", ok, err)
	}
	// 2.0 would drag in base:2.0 (conflict with pinned base:1.0), so the newest
	// conflict-free version 1.0 is chosen.
	if picked.Version != "1.0" || !picked.Compatible {
		t.Errorf("picked = %+v, want {1.0 true}", picked)
	}
}

func TestPickAddVersionIncompatible(t *testing.T) {
	cfg := project(t, `{"dependencies":{"implementation":{"org.x:base":"1.0"}}}`)
	// spec "2" matches only 2.0, which always conflicts -> newest match, flagged.
	picked, ok, err := PickAddVersion(cfg, "implementation", "org.x:lib", "2", []packages.PackageSource{conflictSource()}, nil)
	if err != nil || !ok {
		t.Fatalf("ok=%v err=%v", ok, err)
	}
	if picked.Version != "2.0" || picked.Compatible {
		t.Errorf("picked = %+v, want {2.0 false}", picked)
	}
}

// A candidate is checked in the graph its configuration joins: the main
// graph, the test graph (testImplementation + testRuntimeOnly), or the
// processors' own. lib:2.0 needs base:2.0, so it conflicts only where base:1.0
// is pinned in the same graph.
func TestPickAddVersionChecksTheConfigurationsGraph(t *testing.T) {
	for _, tc := range []struct {
		pinned, added, want string
	}{
		{"implementation", "implementation", "1.0"},
		{"implementation", "testRuntimeOnly", "2.0"},
		{"implementation", "annotationProcessor", "2.0"},
		{"testImplementation", "testRuntimeOnly", "1.0"},
		{"testRuntimeOnly", "testImplementation", "1.0"},
		{"testImplementation", "implementation", "2.0"},
		{"annotationProcessor", "annotationProcessor", "1.0"},
		{"annotationProcessor", "testAnnotationProcessor", "2.0"},
		{"testAnnotationProcessor", "testAnnotationProcessor", "1.0"},
	} {
		cfg := project(t, `{"dependencies":{"`+tc.pinned+`":{"org.x:base":"1.0"}}}`)
		picked, ok, err := PickAddVersion(cfg, tc.added, "org.x:lib", "", []packages.PackageSource{conflictSource()}, nil)
		if err != nil || !ok {
			t.Fatalf("%s into %s: ok=%v err=%v", tc.pinned, tc.added, ok, err)
		}
		if picked.Version != tc.want || !picked.Compatible {
			t.Errorf("base pinned in %s, lib added to %s: picked %+v, want {%s true}", tc.pinned, tc.added, picked, tc.want)
		}
	}
}

func TestPickAddVersionNoMatch(t *testing.T) {
	cfg := project(t, `{}`)
	src := &fakeSource{name: "test", versions: map[string][]string{}}
	if _, ok, err := PickAddVersion(cfg, "implementation", "org.x:y", "", []packages.PackageSource{src}, nil); ok || err != nil {
		t.Errorf("expected no match (ok=false), got ok=%v err=%v", ok, err)
	}
}

func TestPlanUpdatesBumpsWithinMajor(t *testing.T) {
	cfg := project(t, `{"dependencies":{"implementation":{"org.a:a":"1.0"}}}`)
	src := &fakeSource{
		name: "test",
		meta: map[packages.CoordinateString]packages.PackageMetadata{
			"org.a:a:1.1": meta("org.a:a:1.1"),
		},
		versions: map[string][]string{"org.a:a": {"1.0", "1.1", "2.0"}},
	}
	bumps, err := PlanUpdates(cfg, []packages.PackageSource{src})
	if err != nil {
		t.Fatal(err)
	}
	// 1.0 -> 1.1 (stable, same major); 2.0 is a major bump and is skipped.
	want := []DependencyBump{{Configuration: "implementation", Key: "org.a:a", From: "1.0", To: "1.1"}}
	if len(bumps) != 1 || bumps[0] != want[0] {
		t.Errorf("bumps = %+v, want %+v", bumps, want)
	}
}

func TestPlanUpdatesSkipsPrerelease(t *testing.T) {
	cfg := project(t, `{"dependencies":{"implementation":{"org.a:a":"1.0"}}}`)
	src := &fakeSource{
		name:     "test",
		meta:     map[packages.CoordinateString]packages.PackageMetadata{"org.a:a:1.1": meta("org.a:a:1.1")},
		versions: map[string][]string{"org.a:a": {"1.0", "1.1", "1.2-SNAPSHOT"}},
	}
	bumps, err := PlanUpdates(cfg, []packages.PackageSource{src})
	if err != nil {
		t.Fatal(err)
	}
	if len(bumps) != 1 || bumps[0].To != "1.1" {
		t.Errorf("bumps = %+v, want a single 1.0->1.1 (prerelease skipped)", bumps)
	}
}

// TestPlanUpdatesRejectsConflictingBump mirrors src/cli/update.test.ts test #1:
// a's newest (2.0) drags in shared:2.0, conflicting with b's pinned shared:1.0,
// so a moves to the newest conflict-free version (1.5); b is already newest and
// c's only newer release is a pre-release, so neither bumps.
func TestPlanUpdatesRejectsConflictingBump(t *testing.T) {
	cfg := project(t, `{"dependencies":{"implementation":{"g:a":"1.0","g:b":"1.0","g:c":"1.0"}}}`)
	src := &fakeSource{
		name: "test",
		meta: map[packages.CoordinateString]packages.PackageMetadata{
			"g:shared:1.0":  meta("g:shared:1.0"),
			"g:shared:2.0":  meta("g:shared:2.0"),
			"g:a:1.0":       meta("g:a:1.0", "g:shared:1.0"),
			"g:a:1.5":       meta("g:a:1.5", "g:shared:1.0"),
			"g:a:2.0":       meta("g:a:2.0", "g:shared:2.0"),
			"g:b:1.0":       meta("g:b:1.0", "g:shared:1.0"),
			"g:c:1.0":       meta("g:c:1.0"),
			"g:c:2.0-beta1": meta("g:c:2.0-beta1"),
		},
		versions: map[string][]string{
			"g:shared": {"1.0", "2.0"},
			"g:a":      {"1.0", "1.5", "2.0"},
			"g:b":      {"1.0"},
			"g:c":      {"1.0", "2.0-beta1"},
		},
	}
	bumps, err := PlanUpdates(cfg, []packages.PackageSource{src})
	if err != nil {
		t.Fatal(err)
	}
	want := []DependencyBump{{Configuration: "implementation", Key: "g:a", From: "1.0", To: "1.5"}}
	if len(bumps) != 1 || bumps[0] != want[0] {
		t.Errorf("bumps = %+v, want %+v", bumps, want)
	}
}

func TestPlanUpdatesNoneWhenCurrent(t *testing.T) {
	cfg := project(t, `{"dependencies":{"implementation":{"org.a:a":"1.1"}}}`)
	src := &fakeSource{
		name:     "test",
		versions: map[string][]string{"org.a:a": {"1.0", "1.1"}},
	}
	bumps, err := PlanUpdates(cfg, []packages.PackageSource{src})
	if err != nil {
		t.Fatal(err)
	}
	if len(bumps) != 0 {
		t.Errorf("expected no bumps at newest, got %+v", bumps)
	}
}

// A testRuntimeOnly entry moves only as far as the test graph it shares with
// testImplementation stays clean: engine 1.1 wants commons 2 where api has
// commons 1, so it stays at 1.0.
func TestPlanUpdatesChecksTestRuntimeOnlyInTheTestGraph(t *testing.T) {
	cfg := project(t, `{"dependencies":{"testImplementation":{"org.j:api":"1.0"},"testRuntimeOnly":{"org.j:engine":"1.0"}}}`)
	src := &fakeSource{
		name: "test",
		meta: map[packages.CoordinateString]packages.PackageMetadata{
			"org.j:api:1.0":    meta("org.j:api:1.0", "org.j:commons:1"),
			"org.j:engine:1.0": meta("org.j:engine:1.0", "org.j:commons:1"),
			"org.j:engine:1.1": meta("org.j:engine:1.1", "org.j:commons:2"),
			"org.j:commons:1":  meta("org.j:commons:1"),
			"org.j:commons:2":  meta("org.j:commons:2"),
		},
		versions: map[string][]string{"org.j:api": {"1.0"}, "org.j:engine": {"1.0", "1.1"}},
	}
	bumps, err := PlanUpdates(cfg, []packages.PackageSource{src})
	if err != nil {
		t.Fatal(err)
	}
	if len(bumps) != 0 {
		t.Errorf("bumps = %+v, want none (engine 1.1 conflicts with api in the test graph)", bumps)
	}
}

func TestPlanOutdatedReportsWantedAndLatest(t *testing.T) {
	cfg := project(t, `{"dependencies":{"implementation":{"org.x:lib":"1.0","org.x:up":"3.0"}}}`)
	src := &fakeSource{
		name: "test",
		versions: map[string][]string{
			"org.x:lib": {"1.0", "1.2", "2.0"}, // 1.2 in-major (wanted), 2.0 major (latest)
			"org.x:up":  {"2.0", "3.0"},        // already newest
		},
	}
	rows, err := PlanOutdated(cfg, []packages.PackageSource{src})
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 {
		t.Fatalf("rows = %+v, want one (org.x:lib)", rows)
	}
	got := rows[0]
	if got.Key != "org.x:lib" || got.Current != "1.0" || got.Wanted != "1.2" || got.Latest != "2.0" {
		t.Errorf("row = %+v, want {org.x:lib 1.0 1.2 2.0}", got)
	}
}

func TestPlanOutdatedEmptyWhenCurrent(t *testing.T) {
	cfg := project(t, `{"dependencies":{"api":{"org.x:lib":"2.0"}}}`)
	src := &fakeSource{name: "test", versions: map[string][]string{"org.x:lib": {"1.0", "2.0"}}}
	rows, err := PlanOutdated(cfg, []packages.PackageSource{src})
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 0 {
		t.Errorf("expected no outdated rows, got %+v", rows)
	}
}

func TestMajorOfEdgeCases(t *testing.T) {
	// Prefix-up-to-separator, exactly like the TS `version.split(/[.+-]/)[0]`;
	// separator-only or leading-separator versions must not panic.
	for _, tc := range []struct{ version, want string }{
		{"1.2.3", "1"},
		{"2", "2"},
		{".", ""},
		{"-beta", ""},
		{"1-SNAPSHOT", "1"},
		{"", ""},
	} {
		if got := majorOf(tc.version); got != tc.want {
			t.Errorf("majorOf(%q) = %q, want %q", tc.version, got, tc.want)
		}
	}
}

func TestPlanUpdatesBumpsPlatformAndSkipsManaged(t *testing.T) {
	cfg := project(t, `{"dependencies":{"platform":{"org.p:bom":"1.0"},"implementation":{"org.a:a":"","org.b:b":"1.0"}}}`)
	src := &fakeSource{
		name: "test",
		meta: map[packages.CoordinateString]packages.PackageMetadata{
			"org.p:bom:1.0": meta("org.p:bom:1.0"), "org.p:bom:1.1": meta("org.p:bom:1.1"),
			"org.a:a:1": meta("org.a:a:1"), "org.a:a:2": meta("org.a:a:2"),
			"org.b:b:1.0": meta("org.b:b:1.0"), "org.b:b:1.1": meta("org.b:b:1.1"),
		},
		versions: map[string][]string{
			"org.p:bom": {"1.0", "1.1"}, "org.a:a": {"1", "2"}, "org.b:b": {"1.0", "1.1"},
		},
		managed: map[packages.CoordinateString]map[packages.PackageKey]string{
			"org.p:bom:1.0": {"org.a:a": "1"},
			"org.p:bom:1.1": {"org.a:a": "2"},
		},
	}
	bumps, err := PlanUpdates(cfg, []packages.PackageSource{src})
	if err != nil {
		t.Fatal(err)
	}
	// the platform moves (taking the managed a with it), b bumps on its own,
	// and the managed a is never bumped as a dependency
	want := []DependencyBump{
		{Configuration: "platform", Key: "org.p:bom", From: "1.0", To: "1.1"},
		{Configuration: "implementation", Key: "org.b:b", From: "1.0", To: "1.1"},
	}
	if len(bumps) != 2 || bumps[0] != want[0] || bumps[1] != want[1] {
		t.Errorf("bumps = %+v, want %+v", bumps, want)
	}
}

func TestPlanOutdatedIncludesPlatformSkipsManaged(t *testing.T) {
	cfg := project(t, `{"dependencies":{"platform":{"org.p:bom":"1.0"},"implementation":{"org.a:a":""}}}`)
	src := &fakeSource{
		name:     "test",
		versions: map[string][]string{"org.p:bom": {"1.0", "1.2"}, "org.a:a": {"1", "2"}},
	}
	rows, err := PlanOutdated(cfg, []packages.PackageSource{src})
	if err != nil {
		t.Fatal(err)
	}
	want := OutdatedDependency{Configuration: "platform", Key: "org.p:bom", Current: "1.0", Wanted: "1.2", Latest: "1.2"}
	if len(rows) != 1 || rows[0] != want {
		t.Errorf("rows = %+v, want [%+v]", rows, want)
	}
}

func TestPlanUpdatesRejectsPlatformThatDropsManagedEntry(t *testing.T) {
	// bom 1.1 no longer manages org.a:a (declared ""): that candidate is
	// rejected, not an update failure, and the test graph is checked too.
	cfg := project(t, `{"dependencies":{"platform":{"org.p:bom":"1.0"},"implementation":{"org.a:a":""},"testImplementation":{"org.t:t":""}}}`)
	src := &fakeSource{
		name: "test",
		meta: map[packages.CoordinateString]packages.PackageMetadata{
			"org.p:bom:1.0": meta("org.p:bom:1.0"), "org.p:bom:1.1": meta("org.p:bom:1.1"), "org.p:bom:1.2": meta("org.p:bom:1.2"),
			"org.a:a:1": meta("org.a:a:1"), "org.t:t:1": meta("org.t:t:1"),
		},
		versions: map[string][]string{"org.p:bom": {"1.0", "1.1", "1.2"}},
		managed: map[packages.CoordinateString]map[packages.PackageKey]string{
			"org.p:bom:1.0": {"org.a:a": "1", "org.t:t": "1"},
			"org.p:bom:1.1": {"org.a:a": "1"}, // drops the test dependency
			"org.p:bom:1.2": {"org.t:t": "1"}, // drops the compile dependency
		},
	}
	bumps, err := PlanUpdates(cfg, []packages.PackageSource{src})
	if err != nil {
		t.Fatal(err)
	}
	if len(bumps) != 0 {
		t.Errorf("neither candidate manages everything, want no bump; got %+v", bumps)
	}
}
