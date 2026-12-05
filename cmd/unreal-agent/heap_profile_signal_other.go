//go:build !unix

package main

import "context"

func watchHeapProfileSignal(context.Context) {}
