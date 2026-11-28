package main

import (
	"time"
)

type alarm struct {
	d time.Duration

	reset chan struct{}
	done  chan struct{}
}

func newAlarm(d time.Duration) alarm {
	return alarm{
		d: d,

		reset: make(chan struct{}),
		done:  make(chan struct{}),
	}
}

func (a *alarm) Start() {
	go func() {
		t := time.NewTimer(a.d)
		for {
			select {
			case <-t.C:
				close(a.done)
				return

			case <-a.reset:
				t.Reset(a.d)
			}
		}
	}()
}

func (a *alarm) Reset() {
	select {
	case a.reset <- struct{}{}:
	case <-a.done:
	}
}

func (a *alarm) Done() bool {
	select {
	case <-a.done:
		return true
	default:
		return false
	}
}
