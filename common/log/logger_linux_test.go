//go:build linux

/*
   Licensed under the MIT License <http://opensource.org/licenses/MIT>.

   Copyright © 2023-2026 Seagate Technology LLC and/or its Affiliates
   Copyright © 2020-2026 Microsoft Corporation. All rights reserved.

   Permission is hereby granted, free of charge, to any person obtaining a copy
   of this software and associated documentation files (the "Software"), to deal
   in the Software without restriction, including without limitation the rights
   to use, copy, modify, merge, publish, distribute, sublicense, and/or sell
   copies of the Software, and to permit persons to whom the Software is
   furnished to do so, subject to the following conditions:

   The above copyright notice and this permission notice shall be included in all
   copies or substantial portions of the Software.

   THE SOFTWARE IS PROVIDED "AS IS", WITHOUT WARRANTY OF ANY KIND, EXPRESS OR
   IMPLIED, INCLUDING BUT NOT LIMITED TO THE WARRANTIES OF MERCHANTABILITY,
   FITNESS FOR A PARTICULAR PURPOSE AND NONINFRINGEMENT. IN NO EVENT SHALL THE
   AUTHORS OR COPYRIGHT HOLDERS BE LIABLE FOR ANY CLAIM, DAMAGES OR OTHER
   LIABILITY, WHETHER IN AN ACTION OF CONTRACT, TORT OR OTHERWISE, ARISING FROM,
   OUT OF OR IN CONNECTION WITH THE SOFTWARE OR THE USE OR OTHER DEALINGS IN THE
   SOFTWARE
*/

package log

import (
	"os"
	"os/signal"
	"runtime/debug"
	"syscall"
	"time"

	"github.com/stretchr/testify/assert"
)

func (lts *LoggerTestSuite) TestSetupCrashOutputRegistersHookAndHandler() {
	assert := assert.New(lts.T())
	resetCrashOutputState()

	tmp, err := os.CreateTemp("", "cloudfuse-crash-setup-*.log")
	assert.NoError(err)
	defer os.Remove(tmp.Name())
	assert.NoError(tmp.Close())

	// Pre-arm a sentinel SIGHUP listener so the test can confirm signal delivery without risk of
	// the default SIGHUP action (process termination) firing if installation somehow failed.
	sentinel := make(chan os.Signal, 1)
	signal.Notify(sentinel, syscall.SIGHUP)
	defer signal.Stop(sentinel)

	before := hookCount()
	// Use "syslog" so SetupCrashOutput actually installs the SIGHUP handler (base mode skips it).
	SetupCrashOutput("syslog", tmp.Name())
	assert.Equal(before+1, hookCount(), "SetupCrashOutput must register exactly one rotate hook")
	assert.True(sighupInstalled.Load(), "syslog mode must install SIGHUP handler")

	// Invoking rotate hooks must not panic (the registered closure re-runs setCrashOutput).
	assert.NotPanics(invokeRotateHooks)

	// Idempotence: a second call must not register another rotate hook and must not panic. The
	// outer sync.Once in SetupCrashOutput ensures repeated invocations are cheap no-ops.
	hooksAfterFirst := hookCount()
	assert.NotPanics(func() { SetupCrashOutput("syslog", tmp.Name()) })
	assert.Equal(
		hooksAfterFirst,
		hookCount(),
		"second SetupCrashOutput must not register another rotate hook",
	)

	// Signal delivery sanity check: SIGHUP reaches the process (proving signal.Notify was wired).
	handledBefore := sighupHandled.Load()
	assert.NoError(syscall.Kill(syscall.Getpid(), syscall.SIGHUP))
	select {
	case <-sentinel:
		// delivered to the sentinel; our listener may or may not have run yet
	case <-time.After(2 * time.Second):
		lts.T().Fatal("SIGHUP was not delivered to the process within 2s")
	}

	// Also verify that the installed crash-output handler goroutine actually ran, not just that
	// the signal reached the process. Poll the counter since the handler runs asynchronously.
	deadline := time.Now().Add(2 * time.Second)
	for sighupHandled.Load() == handledBefore {
		if time.Now().After(deadline) {
			lts.T().
				Fatalf("crash-output SIGHUP handler did not execute within 2s (before=%d, after=%d)",
					handledBefore, sighupHandled.Load())
		}
		time.Sleep(10 * time.Millisecond)
	}
	assert.Greater(
		sighupHandled.Load(),
		handledBefore,
		"SIGHUP handler goroutine must run at least once",
	)

	// Clean up runtime crash output so it doesn't leak to other tests.
	_ = debug.SetCrashOutput(nil, debug.CrashOptions{})
}
