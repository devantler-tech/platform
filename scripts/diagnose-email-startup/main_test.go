package main

import "testing"

func TestAPIBufferRefusesTruncation(t *testing.T) {
	b := boundedBuffer{limit: 4}
	if n, e := b.Write([]byte("test")); n != 4 || e != nil {
		t.Fatal("complete bounded response failed")
	}
	if n, e := b.Write([]byte("extra")); n != 0 || e == nil || b.String() != "test" {
		t.Fatal("oversized response was silently truncated")
	}
}

type failedWriter struct{ short bool }

// admittedEnvironment models only the five independently required dispatch facts.
