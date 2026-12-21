package common

import (
	"os"
	"regexp"
	"testing"
)

// tygo writes `any /* <expr> */` for constant values it cannot translate,
// such as time.Second. For a type that is harmless, but an `export const`
// stays in the bundled JavaScript and throws "any is not defined" when a
// TypeScript config imports @erpc-cloud/config. tsc does not catch it because
// the policy-eval typings declare a global any() function.
func TestGeneratedTypeScript_NoUntranslatedConstValues(t *testing.T) {
	src, err := os.ReadFile("../typescript/config/src/generated.ts")
	if err != nil {
		t.Fatalf("read generated.ts: %v", err)
	}
	re := regexp.MustCompile(`(?m)^export const \w+(?:\s*:[^=\n]+)?\s*=\s*any\b.*$`)
	for _, line := range re.FindAll(src, -1) {
		t.Errorf("generated.ts exports a constant tygo could not translate: %s", line)
	}
}
