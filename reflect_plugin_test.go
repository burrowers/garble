package main

import (
	"fmt"
	"sync"
	"testing"
)

func TestPluginReflectNames(t *testing.T) {
	old := _garbleNamesState
	t.Cleanup(func() { _garbleNamesState = old })
	_garbleNamesState = nil
	_originalNamesInit("host\noriginal\n")
	var wg sync.WaitGroup
	for i := range 12 {
		wg.Go(func() {
			_originalNamesAdd(fmt.Sprintf("plugin%02d\nfield%02d\n", i, i))
		})
	}
	wg.Wait()
	if got := _originalNames("host"); got != "original" {
		t.Fatalf("host name = %q", got)
	}
	// TODO: check that concurrent registrations all survive.
}
