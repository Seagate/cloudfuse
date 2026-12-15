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
	"compress/gzip"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"runtime/debug"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Seagate/cloudfuse/common"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/suite"
)

type LoggerTestSuite struct {
	suite.Suite
	log_rotate_test_count int
}

func fastTestDebug(lts *LoggerTestSuite) {
	for i := 0; i < lts.log_rotate_test_count; i++ {
		Debug("hello %d", i)
	}
}

func fastTestCrit(lts *LoggerTestSuite) {
	for i := 0; i < lts.log_rotate_test_count; i++ {
		Crit("hello %d", i)
	}
}

func simpleTest(lts *LoggerTestSuite) {
	Crit("Running Simple Test")
	for l := range 3 {
		switch l {
		case 0:
			SetLogLevel(common.ELogLevel.LOG_DEBUG())
		case 1:
			SetLogLevel(common.ELogLevel.LOG_INFO())
		case 2:
			SetLogLevel(common.ELogLevel.LOG_WARNING())
		default:
			SetLogLevel(common.ELogLevel.LOG_ERR())
		}

		Debug("hello %d", l)
		Trace("hello %d", l)
		Info("hello %d", l)
		Warn("hello %d", l)
		Err("hello %d", l)
		Crit("hello %d", l)
	}
}

func (lts *LoggerTestSuite) SetupTest() {
	lts.log_rotate_test_count = (10 * 1000 * 10)
}

func (lts *LoggerTestSuite) TestBaseLogger() {
	assert := assert.New(lts.T())

	cfg := common.LogConfig{
		FilePath:    "./logfile.txt",
		MaxFileSize: 10,
		FileCount:   10,
		Level:       common.ELogLevel.LOG_DEBUG(),
	}
	err := SetDefaultLogger("base", cfg)
	assert.NoError(err, "Failed to set base logger")

	simpleTest(lts)

	SetLogLevel(common.ELogLevel.LOG_DEBUG())
	fastTestDebug(lts)

	SetLogLevel(common.ELogLevel.LOG_CRIT())
	fastTestCrit(lts)

	err = Destroy()
	assert.NoError(err, "Failed to release base logger")
}

func (lts *LoggerTestSuite) TestSilentLogger() {
	assert := assert.New(lts.T())

	cfg := common.LogConfig{}

	err := SetDefaultLogger("silent", cfg)
	assert.NoError(err, "Failed to set silent logger")

	simpleTest(lts)
}

func (lts *LoggerTestSuite) TestSysLogger() {
	assert := assert.New(lts.T())

	cfg := common.LogConfig{
		Level: common.ELogLevel.LOG_DEBUG(),
	}

	err := SetDefaultLogger("syslog", cfg)
	assert.NoError(err, "Failed to set silent logger")

	simpleTest(lts)
}

func (lts *LoggerTestSuite) TestNegative() {
	assert := assert.New(lts.T())
	cfg := common.LogConfig{
		Level: common.ELogLevel.LOG_DEBUG(),
	}

	err := SetDefaultLogger("negative", cfg)
	assert.Error(err, "Negative : did not get logger object")
}

// resetCrashOutputState clears process-global state used by the crash-output / rotation-hook
// machinery so each test starts from a known baseline. logObj is swapped for a fresh silent logger
// because earlier tests may have called Destroy() on a base logger, which closes its channel and
// would cause subsequent Warn/Info calls (e.g. from setCrashOutput) to panic.
//
// The previously-installed SIGHUP listener goroutine (if any) is stopped: signal.Stop unregisters
// the channel from the runtime signal dispatch, and closing the channel lets the "for range"
// goroutine drain the buffer and exit. Without this, tests that call SetupCrashOutput repeatedly
// would leak goroutines still registered for SIGHUP, and future SIGHUPs would fan out to all of
// them, making later tests flaky.
func resetCrashOutputState() {
	rotateHooksMu.Lock()
	rotateHooks = nil
	rotateHooksMu.Unlock()

	if sighupInstalled.Load() && sighupCh != nil {
		signal.Stop(sighupCh)
		close(sighupCh)
		sighupCh = nil
	}
	sighupOnce = sync.Once{}
	sighupInstalled.Store(false)
	sighupHandled.Store(0)
	setupCrashOutputOnce = sync.Once{}

	_ = debug.SetCrashOutput(nil, debug.CrashOptions{})
	logObj = &SilentLogger{}
}

func hookCount() int {
	rotateHooksMu.Lock()
	defer rotateHooksMu.Unlock()
	return len(rotateHooks)
}

func (lts *LoggerTestSuite) TestRegisterLogRotateHook() {
	assert := assert.New(lts.T())
	resetCrashOutputState()

	// nil hook must be a no-op.
	registerLogRotateHook(nil)
	assert.Equal(0, hookCount())

	var order []int
	registerLogRotateHook(func() { order = append(order, 1) })
	registerLogRotateHook(func() { order = append(order, 2) })
	registerLogRotateHook(func() { order = append(order, 3) })
	assert.Equal(3, hookCount())

	invokeRotateHooks()
	assert.Equal([]int{1, 2, 3}, order, "hooks must fire in registration order")

	// Re-invocation must re-run all hooks (they are not one-shot).
	invokeRotateHooks()
	assert.Equal([]int{1, 2, 3, 1, 2, 3}, order)
}

// TestInvokeRotateHooksIsolatesPanics validates that a panicking hook does not prevent later
// hooks from running and does not propagate out of invokeRotateHooks. This matters because
// invokeRotateHooks runs inline on BaseLogger's log-rotation path; a bare panic there would
// take down the log-dumper goroutine and effectively break logging.
func (lts *LoggerTestSuite) TestInvokeRotateHooksIsolatesPanics() {
	assert := assert.New(lts.T())
	resetCrashOutputState()

	var ran []int
	registerLogRotateHook(func() { ran = append(ran, 1) })
	registerLogRotateHook(func() { panic("hook 2 exploded") })
	registerLogRotateHook(func() { ran = append(ran, 3) })

	assert.NotPanics(invokeRotateHooks, "invokeRotateHooks must swallow per-hook panics")
	assert.Equal([]int{1, 3}, ran, "hooks after a panicking hook must still run")
}

func (lts *LoggerTestSuite) TestBaseLoggerRotateInvokesHook() {
	assert := assert.New(lts.T())
	resetCrashOutputState()

	tmpDir := lts.T().TempDir()
	cfg := common.LogConfig{
		FilePath:    filepath.Join(tmpDir, "rotate.log"),
		MaxFileSize: 1,
		FileCount:   3,
		Level:       common.ELogLevel.LOG_DEBUG(),
	}
	err := SetDefaultLogger("base", cfg)
	assert.NoError(err)
	defer func() { _ = Destroy() }()

	var fired int32
	registerLogRotateHook(func() { atomic.AddInt32(&fired, 1) })

	assert.NoError(LogRotate())
	assert.Equal(int32(1), atomic.LoadInt32(&fired))

	assert.NoError(LogRotate())
	assert.Equal(int32(2), atomic.LoadInt32(&fired))
}

func TestLoggerTestSuite(t *testing.T) {
	suite.Run(t, new(LoggerTestSuite))
}

func newCompressionTestLogger(t *testing.T, compress bool) (*BaseLogger, string) {
	t.Helper()

	logFile := filepath.Join(t.TempDir(), "cloudfuse.log")
	logger, err := newBaseLogger(LogFileConfig{
		LogFile:      logFile,
		LogSize:      1024 * 1024,
		LogFileCount: 3,
		LogLevel:     common.ELogLevel.LOG_DEBUG(),
		LogCompress:  compress,
	})
	if err != nil {
		t.Fatalf("newBaseLogger: %v", err)
	}
	t.Cleanup(func() {
		if err := logger.Destroy(); err != nil {
			t.Errorf("Destroy: %v", err)
		}
	})

	return logger, logFile
}

func readCompressedLog(t *testing.T, path string) string {
	t.Helper()

	file, err := os.Open(path)
	if err != nil {
		t.Fatalf("open compressed log: %v", err)
	}
	defer file.Close()

	reader, err := gzip.NewReader(file)
	if err != nil {
		t.Fatalf("create gzip reader: %v", err)
	}
	defer reader.Close()

	content, err := io.ReadAll(reader)
	if err != nil {
		t.Fatalf("read compressed log: %v", err)
	}
	return string(content)
}

func TestBaseLoggerCompressesRotatedFile(t *testing.T) {
	logger, logFile := newCompressionTestLogger(t, true)
	logger.logger.Println("compressed-entry")

	if err := logger.LogRotate(); err != nil {
		t.Fatalf("LogRotate: %v", err)
	}
	logger.compressWg.Wait()

	content := readCompressedLog(t, logFile+".1.gz")
	if !strings.Contains(content, "compressed-entry") {
		t.Fatalf("compressed log does not contain entry: %q", content)
	}
	if _, err := os.Stat(logFile + ".1"); !os.IsNotExist(err) {
		t.Fatalf("plain rotated log still exists: %v", err)
	}
}

func TestNewLoggerPropagatesLogCompress(t *testing.T) {
	logFile := filepath.Join(t.TempDir(), "cloudfuse.log")
	logger, err := NewLogger("base", common.LogConfig{
		FilePath:    logFile,
		MaxFileSize: 1,
		FileCount:   3,
		Level:       common.ELogLevel.LOG_DEBUG(),
		LogCompress: true,
	})
	if err != nil {
		t.Fatalf("NewLogger: %v", err)
	}
	t.Cleanup(func() {
		if err := logger.Destroy(); err != nil {
			t.Errorf("Destroy: %v", err)
		}
	})

	baseLogger, ok := logger.(*BaseLogger)
	if !ok {
		t.Fatalf("expected *BaseLogger, got %T", logger)
	}
	if !baseLogger.fileConfig.LogCompress {
		t.Fatal("expected NewLogger to propagate LogCompress=true to BaseLogger")
	}

	baseLogger.logger.Println("new-logger-compressed-entry")
	if err := baseLogger.LogRotate(); err != nil {
		t.Fatalf("LogRotate: %v", err)
	}
	baseLogger.compressWg.Wait()

	content := readCompressedLog(t, logFile+".1.gz")
	if !strings.Contains(content, "new-logger-compressed-entry") {
		t.Fatalf("compressed log does not contain entry: %q", content)
	}
}

func TestBaseLoggerPreservesOrderAcrossRapidCompressedRotations(t *testing.T) {
	logger, logFile := newCompressionTestLogger(t, true)

	logger.logger.Println("first-rotation")
	if err := logger.LogRotate(); err != nil {
		t.Fatalf("first LogRotate: %v", err)
	}
	logger.logger.Println("second-rotation")
	if err := logger.LogRotate(); err != nil {
		t.Fatalf("second LogRotate: %v", err)
	}
	logger.logger.Println("third-rotation")
	if err := logger.LogRotate(); err != nil {
		t.Fatalf("third LogRotate: %v", err)
	}
	logger.compressWg.Wait()

	content := readCompressedLog(t, logFile+".1.gz")
	if !strings.Contains(content, "third-rotation") {
		t.Fatalf("newest compressed log has wrong content: %q", content)
	}
	content = readCompressedLog(t, logFile+".2.gz")
	if !strings.Contains(content, "second-rotation") {
		t.Fatalf("older compressed log has wrong content: %q", content)
	}
	if _, err := os.Stat(logFile + ".3.gz"); !os.IsNotExist(err) {
		t.Fatalf("compressed log retention exceeded file count: %v", err)
	}
}

func TestLogRotateDoesNotWaitForCompression(t *testing.T) {
	logger, _ := newCompressionTestLogger(t, false)
	logger.compressWg.Add(1)

	rotationDone := make(chan error, 1)
	go func() {
		rotationDone <- logger.LogRotate()
	}()

	select {
	case err := <-rotationDone:
		logger.compressWg.Done()
		if err != nil {
			t.Fatalf("LogRotate: %v", err)
		}
	case <-time.After(time.Second):
		logger.compressWg.Done()
		if err := <-rotationDone; err != nil {
			t.Fatalf("LogRotate after compression release: %v", err)
		}
		t.Fatal("LogRotate waited for in-flight compression")
	}
}
