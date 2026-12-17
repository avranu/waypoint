//go:build windows

package main

import "context"

func watchReloadSignal(context.Context, func()) {}
