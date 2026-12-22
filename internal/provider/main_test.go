package provider

import (
	"fmt"
	"os"
	"testing"

	"github.com/tamld/g8s/internal/testenv"
)

func TestMain(m *testing.M) {
	if os.Getenv("G8S_LIVE_CONTAINMENT") != "" { // the live check needs the real logins
		os.Exit(m.Run())
	}
	home, err := testenv.UseEmptyHome()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	code := m.Run()
	_ = os.RemoveAll(home)
	os.Exit(code)
}
