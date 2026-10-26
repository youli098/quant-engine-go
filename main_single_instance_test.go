package main

import (
	"os"
	"strconv"
	"testing"
)

// TestAcquireSingleInstance 同名互斥体第二次获取必须被识别为"已有实例"
func TestAcquireSingleInstance(t *testing.T) {
	name := `Local\qeng-test-` + strconv.Itoa(os.Getpid())
	h1, ok1 := acquireSingleInstance(name)
	if !ok1 {
		t.Fatal("首次获取互斥体应成功")
	}
	if h1 == 0 {
		t.Fatal("句柄不应为 0")
	}
	_, ok2 := acquireSingleInstance(name)
	if ok2 {
		t.Fatal("第二次获取应返回 false(已有实例)")
	}
}

// TestAcquireSingleInstanceDifferentName 不同名字互不影响
func TestAcquireSingleInstanceDifferentName(t *testing.T) {
	a := `Local\qeng-test-a-` + strconv.Itoa(os.Getpid())
	b := `Local\qeng-test-b-` + strconv.Itoa(os.Getpid())
	if _, ok := acquireSingleInstance(a); !ok {
		t.Fatal("A 应成功")
	}
	if _, ok := acquireSingleInstance(b); !ok {
		t.Fatal("B 与 A 不同名, 也应成功")
	}
}
