// Package app uses lib, one of its own packages and the standard library.
package app

import (
	"fmt"

	"example.com/app/internal/own"
	"example.com/lib"
	_ "example.com/lib/internalonly"
	"example.com/lib/sub"
)

func Print() { fmt.Println(lib.One(), sub.Two(), own.Zero()) }
