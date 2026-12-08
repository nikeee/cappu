package bspserver

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

type sourceItem struct {
	URI       string `json:"uri"`
	Kind      int    `json:"kind"`
	Generated bool   `json:"generated"`
}

// items decodes the {items: [...]} answer of a per-target request.
func items[T any](t *testing.T, c *client, method string, targets ...targetID) []T {
	t.Helper()
	res, _ := c.call(method, map[string]any{"targets": targets})
	var r struct {
		Items []T `json:"items"`
	}
	if err := json.Unmarshal(res, &r); err != nil || len(r.Items) != len(targets) {
		t.Fatalf("%s: %s", method, res)
	}
	return r.Items
}

// buildTarget/sources lists the annotation-processor output of main, and
// that of the test processors for test, as a generated root (#54, #80), so the
// IDE resolves the types processors generate.
func TestSourcesListGeneratedSources(t *testing.T) {
	dir := t.TempDir()
	write(t, filepath.Join(dir, "cappu.json"), "{}")
	write(t, filepath.Join(dir, "src/test/java/app/T.java"), "package app; class T {}")
	c := start(t, dir)
	main, test := targetID{URI: pathToURI(dir) + "?id=main"}, targetID{URI: pathToURI(dir) + "?id=test"}
	got := items[struct {
		Sources []sourceItem `json:"sources"`
	}](t, c, "buildTarget/sources", main, test)
	wantMain := []sourceItem{
		{dirURI(filepath.Join(dir, "src/main/java")), 2, false},
		{dirURI(filepath.Join(dir, "src/generated/java")), 2, false},
		{dirURI(filepath.Join(dir, ".cappu/generated-sources/sources")), 2, true},
	}
	if !slices.Equal(got[0].Sources, wantMain) {
		t.Errorf("main sources: %+v", got[0].Sources)
	}
	wantTest := []sourceItem{
		{dirURI(filepath.Join(dir, "src/test/java")), 2, false},
		{dirURI(filepath.Join(dir, ".cappu/test-build/generated-sources")), 2, true},
	}
	if !slices.Equal(got[1].Sources, wantTest) {
		t.Errorf("test sources: %+v", got[1].Sources)
	}
}

// buildTarget/resources, outputPaths and inverseSources describe the layout
// (#54): resourcePaths for main and src/test/resources for test; .cappu and
// dist as main's output (everything cappu derives or installs, for the IDE to
// leave unindexed) and the test classes as test's; and the target a file
// belongs to by its source root.
func TestResourcesOutputPathsInverseSources(t *testing.T) {
	dir := t.TempDir()
	write(t, filepath.Join(dir, "cappu.json"), `{ "compilerOptions": { "resourcePaths": ["res", "conf"] } }`)
	write(t, filepath.Join(dir, "src/test/java/app/T.java"), "package app; class T {}")
	c := start(t, dir)
	res, _ := c.call("build/initialize", map[string]any{})
	var init struct {
		Capabilities map[string]any `json:"capabilities"`
	}
	_ = json.Unmarshal(res, &init)
	for _, provider := range []string{"resourcesProvider", "outputPathsProvider", "inverseSourcesProvider", "dependencyModulesProvider", "dependencySourcesProvider"} {
		if init.Capabilities[provider] != true {
			t.Errorf("%s not advertised: %s", provider, res)
		}
	}
	main, test := targetID{URI: pathToURI(dir) + "?id=main"}, targetID{URI: pathToURI(dir) + "?id=test"}

	resources := items[struct {
		Target    targetID `json:"target"`
		Resources []string `json:"resources"`
	}](t, c, "buildTarget/resources", main, test)
	if !slices.Equal(resources[0].Resources, []string{dirURI(filepath.Join(dir, "res")), dirURI(filepath.Join(dir, "conf"))}) || resources[0].Target != main {
		t.Errorf("main resources: %+v", resources[0])
	}
	if !slices.Equal(resources[1].Resources, []string{dirURI(filepath.Join(dir, "src/test/resources"))}) {
		t.Errorf("test resources: %+v", resources[1])
	}

	type outputPath struct {
		URI  string `json:"uri"`
		Kind int    `json:"kind"`
	}
	outputs := items[struct {
		OutputPaths []outputPath `json:"outputPaths"`
	}](t, c, "buildTarget/outputPaths", main, test)
	if want := []outputPath{{dirURI(filepath.Join(dir, ".cappu")), 2}, {dirURI(filepath.Join(dir, "dist")), 2}}; !slices.Equal(outputs[0].OutputPaths, want) {
		t.Errorf("main output paths: %+v", outputs[0].OutputPaths)
	}
	if want := []outputPath{{dirURI(filepath.Join(dir, ".cappu/test-build/test-classes")), 2}}; !slices.Equal(outputs[1].OutputPaths, want) {
		t.Errorf("test output paths: %+v", outputs[1].OutputPaths)
	}

	for file, want := range map[string][]targetID{
		"src/main/java/app/M.java":                       {main},
		"src/generated/java/app/G.java":                  {main},
		".cappu/generated-sources/sources/app/P.java":    {main},
		"src/test/java/app/T.java":                       {test},
		".cappu/test-build/generated-sources/app/Q.java": {test},
		"src/test/resources/x.txt":                       {},
		"src/main/javax/A.java":                          {},
		"README.md":                                      {},
	} {
		res, _ := c.call("buildTarget/inverseSources", map[string]any{"textDocument": map[string]string{"uri": pathToURI(filepath.Join(dir, file))}})
		var r struct {
			Targets []targetID `json:"targets"`
		}
		if err := json.Unmarshal(res, &r); err != nil || r.Targets == nil || !slices.Equal(r.Targets, want) {
			t.Errorf("inverseSources %s: %s, want %v", file, res, want)
		}
	}
}

// buildTarget/cleanCache deletes what `cappu clean` deletes (#54), whichever
// target it names: main and test share the output tree (main's classes are on
// the test classpath, the generated sources feed main). Installed jars stay.
func TestCleanCacheCleansTheProject(t *testing.T) {
	if _, err := exec.LookPath("javac"); err != nil {
		t.Skip("javac not available")
	}
	dir := t.TempDir()
	write(t, filepath.Join(dir, "cappu.json"), "{}")
	write(t, filepath.Join(dir, "src/main/java/app/M.java"), "package app; public class M { public static void main(String[] a) {} }")
	write(t, filepath.Join(dir, "src/test/java/app/T.java"), "package app; class T {}")
	write(t, filepath.Join(dir, "dist/app.jar"), "")
	write(t, filepath.Join(dir, ".cappu/generated-sources/sources/app/G.java"), "package app; class G {}")
	emptyJar(t, filepath.Join(dir, ".cappu/lib/classes/dep.jar"))
	c := start(t, dir)
	main, test := targetID{URI: pathToURI(dir) + "?id=main"}, targetID{URI: pathToURI(dir) + "?id=test"}
	if res, _ := c.call("buildTarget/compile", map[string]any{"targets": []targetID{main}}); !strings.Contains(string(res), `"statusCode":1`) {
		t.Fatalf("compile: %s", res)
	}

	res, _ := c.call("buildTarget/cleanCache", map[string]any{"targets": []targetID{test}})
	var r struct {
		Message string `json:"message"`
		Cleaned bool   `json:"cleaned"`
	}
	_ = json.Unmarshal(res, &r)
	if !r.Cleaned || !strings.Contains(r.Message, filepath.Join(dir, ".cappu/test-build")) {
		t.Errorf("cleanCache: %s", res)
	}
	for _, gone := range []string{"dist", ".cappu/test-build", ".cappu/generated-sources"} {
		if _, err := os.Stat(filepath.Join(dir, gone)); !os.IsNotExist(err) {
			t.Errorf("%s survived the clean: %v", gone, err)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, ".cappu/lib/classes/dep.jar")); err != nil {
		t.Errorf("the clean took an installed jar: %v", err)
	}
	env := items[struct {
		MainClasses []any `json:"mainClasses"`
	}](t, c, "buildTarget/jvmRunEnvironment", main)
	if len(env[0].MainClasses) != 0 {
		t.Errorf("main classes of deleted classes: %+v", env[0].MainClasses)
	}

	res, _ = c.call("buildTarget/cleanCache", map[string]any{"targets": []targetID{main}})
	_ = json.Unmarshal(res, &r)
	if !r.Cleaned || r.Message != "nothing to clean" {
		t.Errorf("second cleanCache: %s", res)
	}
}

// Without a cappu.json there is no project to clean: cleanCache says so and
// deletes nothing.
func TestCleanCacheWithoutCappuJSON(t *testing.T) {
	dir := t.TempDir()
	write(t, filepath.Join(dir, "dist/app.jar"), "")
	c := start(t, dir)
	res, _ := c.call("buildTarget/cleanCache", map[string]any{"targets": []targetID{{URI: pathToURI(dir) + "?id=main"}}})
	var r struct {
		Message string `json:"message"`
		Cleaned bool   `json:"cleaned"`
	}
	_ = json.Unmarshal(res, &r)
	if r.Cleaned || !strings.Contains(r.Message, "cappu.json") {
		t.Errorf("cleanCache: %s", res)
	}
	if _, err := os.Stat(filepath.Join(dir, "dist/app.jar")); err != nil {
		t.Errorf("deleted without a project: %v", err)
	}
}
