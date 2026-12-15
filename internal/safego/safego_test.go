package safego

import "testing"

func TestGoRecoversPanic(t *testing.T) {
	done := make(chan struct{})
	Go(func() {
		defer close(done)
		panic("boom")
	})
	<-done
}

func TestGoRunsFunc(t *testing.T) {
	done := make(chan struct{})
	Go(func() {
		close(done)
	})
	<-done
}
