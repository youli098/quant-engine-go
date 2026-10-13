//go:build !windows

package main

// setStderrHandle 非 Windows 平台 no-op(os.Stderr 赋值已足够, fd 2 由 os.Stderr 继承)。
import "os"

func setStderrHandle(f *os.File) {}
