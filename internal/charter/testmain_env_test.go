package charter

import (
	"os"
	"testing"

	"github.com/tamld/g8s/internal/testenv"
)

func TestMain(m *testing.M) {
	testenv.Main(m)
}

func TestMain_ScrubsAmbientDelegationEnv(t *testing.T) {
	for _, key := range testenv.AmbientDelegationEnvVars() {
		if got, present := os.LookupEnv(key); present {
			t.Errorf("ambient delegation env %q = %q, want empty", key, got)
		}
	}
}
