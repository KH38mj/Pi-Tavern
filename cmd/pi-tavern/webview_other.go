//go:build !windows || !amd64

package main

func prepareWebView() func() { return func() {} }
