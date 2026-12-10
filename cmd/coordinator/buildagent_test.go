package main

import (
	"testing"
	"time"
)

func TestParseBuildAgent(t *testing.T) {
	a, err := parseBuildAgent(nil)
	if err != nil || a.Root != "coordinator-builds" || a.Slots != 2 || a.MaxBytes != 100<<30 || a.Keep != 72*time.Hour {
		t.Errorf("defaults: %+v, %v", a, err)
	}
	a, err = parseBuildAgent([]string{"-root", "/srv/builds", "-slots", "4", "-max-disk-gb", "5", "-keep", "1h"})
	if err != nil || a.Root != "/srv/builds" || a.Slots != 4 || a.MaxBytes != 5<<30 || a.Keep != time.Hour {
		t.Errorf("flags: %+v, %v", a, err)
	}
	for _, argv := range [][]string{{"-slots", "0"}, {"-max-disk-gb", "0"}, {"-keep", "0s"}, {"-root", ""}, {"extra"}, {"-nope"}} {
		if _, err := parseBuildAgent(argv); err == nil {
			t.Errorf("%v is accepted", argv)
		}
	}
}
