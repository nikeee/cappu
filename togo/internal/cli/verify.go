package cli

import (
	"fmt"
	"os"

	"github.com/nikeee/cappu/internal/config"
	"github.com/nikeee/cappu/internal/lockfile"
)

// RunVerify handles `cappu verify`: check the jars currently in the lib
// directories against the SHA-256 sums in cappu-lock.json. Read-only; exits
// non-zero on any mismatch or missing jar. Port of src/cli/verify.ts.
func RunVerify(cfg *config.Config) int {
	result := lockfile.VerifyInstalled(cfg)
	if !result.FromLock {
		// A dep-free project with no lock is vacuously verified (matching
		// `install --locked`), not an error.
		d := cfg.Dependencies
		if len(d.Platform) == 0 && len(d.API) == 0 && len(d.Implementation) == 0 &&
			len(d.CompileOnly) == 0 && len(d.RuntimeOnly) == 0 &&
			len(d.AnnotationProcessor) == 0 && len(d.TestImplementation) == 0 &&
			len(d.TestRuntimeOnly) == 0 && len(d.TestAnnotationProcessor) == 0 {
			fmt.Fprintln(os.Stderr, "0 ok, 0 modified, 0 missing")
			return 0
		}
		fmt.Fprintln(os.Stderr, "cappu: no cappu-lock.json to verify against; run `cappu install` first")
		emitAnnotation("error", "no cappu-lock.json to verify against; run `cappu install` first", AnnotationLocation{})
		return 1
	}
	for _, id := range result.Modified {
		fmt.Fprintf(os.Stderr, "error: %s: installed jar does not match cappu-lock.json\n", id)
		emitAnnotation("error", fmt.Sprintf("%s: installed jar does not match cappu-lock.json", id), AnnotationLocation{})
	}
	for _, id := range result.Missing {
		fmt.Fprintf(os.Stderr, "error: %s: locked but not installed (run `cappu install`)\n", id)
		emitAnnotation("error", fmt.Sprintf("%s: locked but not installed (run `cappu install`)", id), AnnotationLocation{})
	}
	fmt.Fprintf(os.Stderr, "%d ok, %d modified, %d missing\n",
		len(result.OK), len(result.Modified), len(result.Missing))
	if len(result.Modified)+len(result.Missing) > 0 {
		return 1
	}
	return 0
}
