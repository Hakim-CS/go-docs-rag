package app_test

import (
	"testing"

	"example.com/app"
	"example.com/lib/exttest"
)

func TestFromOutside(t *testing.T) { exttest.Check(t, app.Print) }
