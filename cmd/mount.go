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

package cmd

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net/http"

	//nolint:gosec // G108: pprof for runtime profiling, exposed on demand via --profiler-port
	_ "net/http/pprof"
	"os"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"runtime/pprof"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Seagate/cloudfuse/common"
	"github.com/Seagate/cloudfuse/common/config"
	"github.com/Seagate/cloudfuse/common/log"
	"github.com/Seagate/cloudfuse/internal"
	"github.com/awnumar/memguard"

	"github.com/sevlyar/go-daemon"
	"github.com/spf13/cobra"
)

type LogOptions struct {
	Type           string `config:"type"             yaml:"type,omitempty"`
	LogLevel       string `config:"level"            yaml:"level,omitempty"`
	LogFilePath    string `config:"file-path"        yaml:"file-path,omitempty"`
	MaxLogFileSize uint64 `config:"max-file-size-mb" yaml:"max-file-size-mb,omitempty"`
	LogFileCount   uint64 `config:"file-count"       yaml:"file-count,omitempty"`
	LogGoroutineID bool   `config:"goroutine-id"     yaml:"goroutine-id,omitempty"`
	TimeTracker    bool   `config:"track-time"       yaml:"track-time,omitempty"`
	LogCompress    bool   `config:"compress"         yaml:"compress,omitempty"`
}

// distributedCacheMountOptions contains only the discovery values mount needs
// to determine whether distributed_cache should be included in the pipeline.
type distributedCacheMountOptions struct {
	DiscoveryEndpoint string `config:"discovery-endpoint"`
	ServerList        string `config:"server-list"`
}

func (opt distributedCacheMountOptions) isConfigured() bool {
	return opt.DiscoveryEndpoint != "" || opt.ServerList != ""
}

type mountOptions struct {
	MountPath      string
	inputMountPath string
	ConfigFile     string

	DryRun              bool
	Logging             LogOptions     `config:"logging"`
	Components          []string       `config:"components"`
	Foreground          bool           `config:"foreground"`
	NonEmpty            bool           `config:"nonempty"`
	DefaultWorkingDir   string         `config:"default-working-dir"`
	CPUProfile          string         `config:"cpu-profile"`
	MemProfile          string         `config:"mem-profile"`
	PassPhrase          string         `config:"passphrase"`
	SecureConfig        bool           `config:"secure-config"`
	DynamicProfiler     bool           `config:"dynamic-profile"`
	ProfilerPort        int            `config:"profiler-port"`
	ProfilerIP          string         `config:"profiler-ip"`
	MonitorOpt          monitorOptions `config:"health_monitor"`
	WaitForMount        time.Duration  `config:"wait-for-mount"`
	LazyWrite           bool           `config:"lazy-write"`
	EntryCacheTimeout   int            `config:"list-cache-timeout"`
	EnableRemountUser   bool
	EnableRemountSystem bool
	ServiceUser         string
	PassphrasePipe      string

	LibfuseOptions []string `config:"libfuse-options"`

	DistributedCache distributedCacheMountOptions `config:"distributed_cache"`
}

var options mountOptions

func (opt *mountOptions) validate(skipNonEmptyMount bool) error {
	if opt.MountPath == "" {
		return fmt.Errorf("mount path not provided")
	}

	// Windows requires that the mount directory does not exist while
	// linux requires that the directory does exist. So we skip these
	// checks if
	if runtime.GOOS == "windows" {
		_, err := os.Stat(opt.MountPath)
		if !os.IsNotExist(err) {
			return fmt.Errorf("mount directory already exists")
		}
	} else {
		if _, err := os.Stat(opt.MountPath); os.IsNotExist(err) {
			return fmt.Errorf("mount directory does not exist")
		} else if common.IsDirectoryMounted(opt.MountPath) {
			// Try to cleanup the stale mount
			log.Info("Mount::validate : Mount directory is already mounted, trying to cleanup")
			active, err := common.IsMountActive(opt.inputMountPath)
			if active || err != nil {
				// Previous mount is still active so we need to fail this mount
				return fmt.Errorf("directory is already mounted")
			} else {
				// Previous mount is in stale state so lets cleanup the state
				log.Info("Mount::validate : Cleaning up stale mount")
				if err = unmountCloudfuse(opt.MountPath, true, true); err != nil {
					return fmt.Errorf(
						"directory is already mounted, unmount manually before remount [%v]",
						err.Error(),
					)
				}
			}
		} else if !skipNonEmptyMount && !common.IsDirectoryEmpty(opt.MountPath) {
			return fmt.Errorf("mount directory is not empty")
		}
	}

	if err := common.ELogLevel.Parse(opt.Logging.LogLevel); err != nil {
		return fmt.Errorf("invalid log level [%s]", err.Error())
	}

	if opt.DefaultWorkingDir != "" {
		common.DefaultWorkDir = opt.DefaultWorkingDir

		if opt.Logging.LogFilePath == common.DefaultLogFilePath {
			// If default-working-dir is set then default log path shall be set to that path
			// Ignore if specific log-path is provided by user
			opt.Logging.LogFilePath = common.JoinUnixFilepath(
				common.DefaultWorkDir,
				"cloudfuse.log",
			)
		}

		common.DefaultLogFilePath = common.JoinUnixFilepath(common.DefaultWorkDir, "cloudfuse.log")
	}

	err := common.CreateDefaultDirectory()
	if err != nil {
		return fmt.Errorf("failed to create default work dir [%s]", err.Error())
	}

	opt.Logging.LogFilePath = common.ExpandPath(opt.Logging.LogFilePath)
	if !common.DirectoryExists(filepath.Dir(opt.Logging.LogFilePath)) {
		err := os.MkdirAll(filepath.Dir(opt.Logging.LogFilePath), os.FileMode(0776)|os.ModeDir)
		if err != nil {
			return fmt.Errorf("invalid log file path [%s]", err.Error())
		}
	}

	// A user provided value of 0 doesn't make sense for MaxLogFileSize or LogFileCount.
	if opt.Logging.MaxLogFileSize == 0 {
		opt.Logging.MaxLogFileSize = common.DefaultMaxLogFileSize
	}

	if opt.Logging.LogFileCount == 0 {
		opt.Logging.LogFileCount = common.DefaultLogFileCount
	}

	return nil
}

func OnConfigChange() {
	newLogOptions := &LogOptions{}
	err := config.UnmarshalKey("logging", newLogOptions)
	if err != nil {
		log.Err("Mount::OnConfigChange : Invalid logging options [%s]", err.Error())
	}

	var logLevel common.LogLevel
	err = logLevel.Parse(newLogOptions.LogLevel)
	if err != nil {
		log.Err("Mount::OnConfigChange : Invalid log level [%s]", newLogOptions.LogLevel)
	}

	err = log.SetConfig(common.LogConfig{
		Level:       logLevel,
		FilePath:    common.ExpandPath(newLogOptions.LogFilePath),
		MaxFileSize: newLogOptions.MaxLogFileSize,
		FileCount:   newLogOptions.LogFileCount,
		TimeTracker: newLogOptions.TimeTracker,
	})

	if err != nil {
		log.Err("Mount::OnConfigChange : Unable to reset Logging options [%s]", err.Error())
	}
}

// parseConfig : Based on config file or encrypted data parse the provided config
func parseConfig() error {
	options.ConfigFile = common.ExpandPath(options.ConfigFile)

	// Based on extension decide file is encrypted or not
	if options.SecureConfig ||
		filepath.Ext(options.ConfigFile) == SecureConfigExtension {

		// Validate config is to be secured on write or not
		if options.PassPhrase == "" && options.PassphrasePipe == "" {
			options.PassPhrase = os.Getenv(SecureConfigEnvName)
			if options.PassPhrase == "" {
				return errors.New(
					"no passphrase provided to decrypt the config file.\n Either use --passphrase cli option or store passphrase in CLOUDFUSE_SECURE_CONFIG_PASSPHRASE environment variable",
				)
			}
		} else if options.PassphrasePipe != "" && runtime.GOOS == "windows" {
			var err error
			options.PassPhrase, err = readPassphraseFromPipe(options.PassphrasePipe, 10*time.Second)
			if err != nil {
				return errors.New(
					"no passphrase read from named pipe",
				)
			}
		}

		encryptedPassphrase = memguard.NewEnclave([]byte(options.PassPhrase))

		cipherText, err := os.ReadFile(options.ConfigFile)
		if err != nil {
			return fmt.Errorf(
				"failed to read encrypted config file %s [%s]",
				options.ConfigFile,
				err.Error(),
			)
		}

		plainText, err := common.DecryptData(cipherText, encryptedPassphrase)
		if err != nil {
			return fmt.Errorf(
				"failed to decrypt config file %s [%s]",
				options.ConfigFile,
				err.Error(),
			)
		}

		config.SetConfigFile(options.ConfigFile)
		config.SetSecureConfigOptions(encryptedPassphrase)
		err = config.ReadFromConfigBuffer(plainText)
		if err != nil {
			return fmt.Errorf("invalid decrypted config file [%s]", err.Error())
		}

	} else {
		err := config.ReadFromConfigFile(options.ConfigFile)
		if err != nil {
			return fmt.Errorf("invalid config file [%s]", err.Error())
		}
	}

	return nil
}

// We use the cobra library to provide a CLI for Cloudfuse.
// Look at https://cobra.dev/ for more information
var mountCmd = &cobra.Command{
	Use:        "mount <mount path>",
	Short:      "Mount the container as a filesystem",
	Long:       "Mount the container as a filesystem",
	Aliases:    []string{"mnt"},
	SuggestFor: []string{"mout"},
	GroupID:    groupCore,
	Args:       cobra.ExactArgs(1),
	Example: `  # Mount with a config file
  cloudfuse mount ~/mycontainer --config-file=config.yaml

  # Mount in foreground mode for debugging
  cloudfuse mount ~/mycontainer --config-file=config.yaml --foreground

  # Dry run to test configuration
  cloudfuse mount ~/mycontainer --config-file=config.yaml --dry-run`,
	// Directory completion for mount path argument
	ValidArgsFunction: func(_ *cobra.Command, args []string, _ string) ([]string, cobra.ShellCompDirective) {
		if len(args) > 0 {
			return nil, cobra.ShellCompDirectiveNoFileComp
		}
		return nil, cobra.ShellCompDirectiveFilterDirs
	},
	RunE: func(_ *cobra.Command, args []string) error {
		options.inputMountPath = args[0]
		options.MountPath = common.ExpandPath(args[0])
		common.MountPath = options.MountPath

		directIO := false

		if options.ConfigFile == "" {
			// Config file is not set in cli parameters
			// Cloudfuse defaults to config.yaml in current directory
			// If the file does not exist then user might have configured required things in env variables
			// Fall back to defaults and let components fail if all required env variables are not set.
			_, err := os.Stat(common.DefaultConfigFilePath)
			if err != nil && os.IsNotExist(err) {
				return errors.New("failed to initialize new pipeline :: config file not provided")
			} else {
				options.ConfigFile = common.DefaultConfigFilePath
			}
		}

		err := parseConfig()
		if err != nil {
			return err
		}

		err = config.Unmarshal(&options)
		if err != nil {
			return fmt.Errorf("failed to unmarshal config [%s]", err.Error())
		}

		options.Foreground = options.Foreground || options.DryRun

		// handle Windows background mount (formerly "service mount")
		if !options.Foreground && runtime.GOOS == "windows" {
			// validate mount path
			options.MountPath = strings.ReplaceAll(common.ExpandPath(args[0]), "\\", "/")
			if options.MountPath == "" {
				return errors.New("mount path not provided")
			}
			if _, err := os.Stat(options.MountPath); errors.Is(err, fs.ErrExist) || err == nil {
				return errors.New("mount path exists")
			}
			// Convert the path into a full path so WinFSP can see the config file
			configPath, err := filepath.Abs(options.ConfigFile)
			if err != nil {
				return errors.New("config file does not exist")
			}
			options.ConfigFile = configPath
			if _, err := os.Stat(options.ConfigFile); errors.Is(err, fs.ErrNotExist) {
				return errors.New("config file does not exist")
			}
			// mount using WinFSP, and persist on reboot
			err = createMountInstance(options.EnableRemountUser, options.EnableRemountSystem)
			if err != nil {
				return fmt.Errorf("failed to mount instance [%s]", err.Error())
			}

			return nil
		}

		// Translate the FUSE-style `-o ro` (also `ro=true`) into the cloudfuse
		// `read-only` config key early, so downstream checks (e.g. the
		// distributed_cache read-only requirement) see it regardless of whether
		// the user used --read-only or -o ro. The full libfuse-options loop
		// below still handles the remaining options.
		applyLibfuseReadOnlyOption(options.LibfuseOptions)

		// Reject mixed distributed_cache/L1 configs and fan out distributed_cache
		// tuning knobs onto block_cache. Runs before synthesis so it sees the
		// user's original components list.
		if err = normalizeDistCacheConfig(options.Components); err != nil {
			return err
		}

		if len(options.Components) == 0 {
			pipeline := []string{"libfuse"}
			if options.DistributedCache.isConfigured() {
				pipeline = append(pipeline, "distributed_cache") // L2 cache
			} else {
				pipeline = append(pipeline, "file_cache")
			}
			pipeline = append(pipeline, "attr_cache")

			if options.DistributedCache.isConfigured() {
				// distributed_cache only works with azstorage, so don't probe S3
				if containers, err := getContainerListAzure(); len(containers) != 0 && err == nil {
					pipeline = append(pipeline, "azstorage")
				} else {
					return fmt.Errorf(
						"failed to initialize new pipeline :: distributed_cache requires azstorage, but no Azure container was found: %v",
						err,
					)
				}
			} else if containers, err := getBucketListS3(); len(containers) != 0 && err == nil {
				pipeline = append(pipeline, "s3storage")
			} else if containers, err = getContainerListAzure(); len(containers) != 0 && err == nil {
				pipeline = append(pipeline, "azstorage")
			} else {
				return errors.New(
					"failed to initialize new pipeline :: unable to determine cloud provider. no pipeline components found in the config: " + err.Error(),
				)
			}
			options.Components = pipeline
		}

		// Splice block_cache in before distributed_cache if the user listed
		// distributed_cache in components: without block_cache. Idempotent.
		options.Components = injectBlockCacheForDistCache(options.Components)

		if config.IsSet("entry_cache.timeout-sec") || options.EntryCacheTimeout > 0 {
			options.Components = append(
				options.Components[:1],
				append([]string{"entry_cache"}, options.Components[1:]...)...)
		}

		if err = common.ValidatePipeline(options.Components); err != nil {
			// file-cache, block-cache and xload are mutually exclusive
			log.Err("mount: invalid pipeline components [%s]", err.Error())
			return fmt.Errorf("invalid pipeline components [%s]", err.Error())
		}

		// Passed in config file
		if common.ComponentInPipeline(options.Components, "block_cache") {
			// CLI overriding the pipeline to inject block-cache
			options.Components = common.UpdatePipeline(options.Components, "block_cache")
		}

		if common.ComponentInPipeline(options.Components, "xload") {
			// CLI overriding the pipeline to inject xload
			options.Components = common.UpdatePipeline(options.Components, "xload")
			config.Set("read-only", "true") // preload is only supported in read-only mode
		}

		if config.IsSet("libfuse-options") {
			for _, raw := range options.LibfuseOptions {
				v := strings.TrimSpace(raw)
				key, val, hasEq := strings.Cut(v, "=")

				if ignoreFuseOptions(v) {
					continue
				} else if v == "allow_other" || (hasEq && key == "allow_other" && val == "true") {
					config.Set("allow-other", "true")
				} else if hasEq && key == "attr_timeout" {
					config.Set("lfuse.attribute-expiration-sec", val)
				} else if hasEq && key == "entry_timeout" {
					config.Set("lfuse.entry-expiration-sec", val)
				} else if hasEq && key == "negative_timeout" {
					config.Set("lfuse.negative-entry-expiration-sec", val)
				} else if v == "ro" || (hasEq && key == "ro" && val == "true") {
					config.Set("read-only", "true")
				} else if v == "allow_root" || (hasEq && key == "allow_root" && val == "true") {
					config.Set("allow-root", "true")
				} else if v == "nonempty" || (hasEq && key == "nonempty" && val == "true") {
					// For fuse3, -o nonempty mount option has been removed and
					// mounting over non-empty directories is now always allowed.
					// For fuse2, this option is supported.
					options.NonEmpty = true
					config.Set("nonempty", "true")
				} else if hasEq && key == "umask" {
					umask, err := parseUmaskOption(val)
					if err != nil {
						return err
					}
					config.Set("lfuse.umask", fmt.Sprint(umask))
				} else if hasEq && key == "uid" {
					valUint, err := strconv.ParseUint(val, 10, 32)
					if err != nil {
						return fmt.Errorf("failed to parse uid [%s]", err.Error())
					}
					config.Set("lfuse.uid", fmt.Sprint(valUint))
				} else if hasEq && key == "gid" {
					valUint, err := strconv.ParseUint(val, 10, 32)
					if err != nil {
						return fmt.Errorf("failed to parse gid [%s]", err.Error())
					}
					config.Set("lfuse.gid", fmt.Sprint(valUint))
				} else if v == "direct_io" || (hasEq && key == "direct_io" && val == "true") {
					config.Set("lfuse.direct-io", "true")
					config.Set("direct-io", "true")
					directIO = true
				} else {
					return errors.New(common.FuseAllowedFlags)
				}
			}
		}

		// Check if direct-io is enabled in the config file.
		if !directIO {
			_ = config.UnmarshalKey("libfuse.direct-io", &directIO)
			if directIO {
				config.Set("direct-io", "true")
			}
		}

		if config.IsSet("disable-kernel-cache") && directIO {
			// Both flag shall not be enable together
			return fmt.Errorf("direct-io and disable-kernel-cache cannot be enabled together")
		}

		if !config.IsSet("logging.file-path") {
			options.Logging.LogFilePath = common.DefaultLogFilePath
		}

		if !config.IsSet("logging.level") {
			options.Logging.LogLevel = "LOG_WARNING"
		}

		err = options.validate(options.NonEmpty)
		if err != nil {
			return err
		}

		var logLevel common.LogLevel
		err = logLevel.Parse(options.Logging.LogLevel)
		if err != nil {
			return fmt.Errorf("invalid log level [%s]", err.Error())
		}

		// If goroutine-id is not set in config file, then set it based on log level.
		// For LOG_DEBUG level, enable goroutine-id by default.
		if !config.IsSet("logging.goroutine-id") {
			if logLevel >= common.ELogLevel.LOG_DEBUG() {
				options.Logging.LogGoroutineID = true
			} else {
				options.Logging.LogGoroutineID = false
			}
		}

		err = log.SetDefaultLogger(options.Logging.Type, common.LogConfig{
			FilePath:       options.Logging.LogFilePath,
			MaxFileSize:    options.Logging.MaxLogFileSize,
			FileCount:      options.Logging.LogFileCount,
			Level:          logLevel,
			TimeTracker:    options.Logging.TimeTracker,
			LogGoroutineID: options.Logging.LogGoroutineID,
			LogCompress:    options.Logging.LogCompress,
		})
		if err != nil {
			return fmt.Errorf("failed to initialize logger [%s]", err.Error())
		}

		// It's best to destroy the logger before we return to the caller, as caller may abruptly exit on error and we
		// might lose some logs in the channel which are not yet flushed to the file in case of not destroying the logger
		defer func() {
			_ = log.Destroy()
		}()

		if !disableVersionCheck {
			err := VersionCheck()
			if err != nil {
				log.Err("%s", err.Error())
			}
		}

		common.EnableMonitoring = options.MonitorOpt.EnableMon

		// check if blobfuse stats monitor is added in the disable list
		if slices.Contains(options.MonitorOpt.DisableList, common.CfuseStats) {
			common.CfsDisabled = true
		}

		config.Set("mount-path", options.MountPath)

		var pipeline *internal.Pipeline

		log.Crit(
			"Starting Cloudfuse Mount : %s on [%s]",
			common.CloudfuseVersion,
			common.GetCurrentDistro(),
		)
		log.Info("Mount Command: %s", os.Args)
		log.Crit("Logging level set to : %s", logLevel.String())
		log.Crit("Log options: %+v", options.Logging)
		log.Debug("Mount allowed on nonempty path : %v", options.NonEmpty)

		// Mirror runtime panic/fatal stack traces to a log file (in addition to stderr, which the daemon library
		// redirects to the per-mount .trace file). Also re-attaches the fd after in-process rotation and on SIGHUP
		// from external rotators (logrotate, AKS Blob CSI driver, ...). Captures panics in any goroutine, including
		// those spawned by libfuse callbacks. Called after the first log.Crit so that in syslog mode rsyslog has
		// already created /var/log/cloudfuse.log.
		log.SetupCrashOutput(options.Logging.Type, options.Logging.LogFilePath)

		if directIO {
			// Direct IO is enabled, so remove the attr-cache from the pipeline
			for i, name := range options.Components {
				if name == "attr_cache" {
					options.Components = append(options.Components[:i], options.Components[i+1:]...)
					log.Crit(
						"Mount::runPipeline : Direct IO enabled, removing attr_cache from pipeline",
					)
					break
				}
			}
		}

		// Clean up any cache directory if cleanup-on-start is set from the cli parameter or specified in parameter in
		// config file for a specific component for file-cache, block-cache, xload.
		err = options.tempCacheCleanup()
		if err != nil {
			return err
		}

		common.ForegroundMount = options.Foreground

		// If on Linux start with the go daemon
		// If on Windows, don't use the daemon since it is not supported
		if runtime.GOOS == "windows" {
			pipeline, err = internal.NewPipeline(options.Components, true)
		} else {
			pipeline, err = internal.NewPipeline(options.Components, !daemon.WasReborn())
		}

		if err != nil {
			if err.Error() == "Azure CLI not found on path" {
				log.Err(
					"mount : failed to initialize new pipeline :: To authenticate using MSI with object-ID, ensure Azure CLI is installed. Alternatively, use app/client ID or resource ID for authentication. [%v]",
					err,
				)
				return fmt.Errorf(
					"failed to initialize new pipeline :: To authenticate using MSI with object-ID, ensure Azure CLI is installed. Alternatively, use app/client ID or resource ID for authentication. [%s]",
					err.Error(),
				)
			}

			log.Err("mount :  failed to initialize new pipeline [%v]", err)
			return fmt.Errorf("mount : failed to initialize new pipeline [%s]", err.Error())
		}

		// Dry run ends here
		if options.DryRun {
			log.Trace("Dry-run complete")
			return nil
		}

		log.Info("mount: Mounting cloudfuse on %s", options.MountPath)
		// handle background mount on Linux
		if !options.Foreground && runtime.GOOS != "windows" {
			pidFile := strings.ReplaceAll(options.MountPath, "/", "_") + ".pid"
			pidFileName := filepath.Join(os.ExpandEnv(common.DefaultWorkDir), pidFile)

			// Delete the pidFile if it already exists which prevents a failed to daemonize error
			// See https://github.com/sevlyar/go-daemon/issues/37
			err := os.Remove(pidFileName)
			if err != nil && !errors.Is(err, fs.ErrNotExist) {
				return fmt.Errorf("mount: failed to remove pidFile [%v]", err.Error())
			}

			if options.EnableRemountSystem {
				// Check if the user exists
				if options.ServiceUser == "" {
					return fmt.Errorf(
						"mount: service user is required when enabling remount as system on Linux. " +
							"Pass --service-remount-user with the user the service will run as on remount",
					)
				}

				serviceName, err := installRemountService(
					options.ServiceUser,
					options.MountPath,
					options.ConfigFile,
				)
				if err != nil {
					return fmt.Errorf(
						"mount: failed to install service to remount on restart [%v]",
						err.Error(),
					)
				}

				err = startService(serviceName)
				if err != nil {
					return fmt.Errorf(
						"mount: failed to start service using remount on restart [%v]",
						err.Error(),
					)
				}
			} else {
				pid := os.Getpid()
				fname := fmt.Sprintf("/tmp/cloudfuse.%v", pid)

				ctx := context.Background()
				err = createDaemon(pipeline, ctx, pidFileName, 0644, 022, fname)
				if err != nil {
					return fmt.Errorf("mount: failed to create daemon [%v]", err.Error())
				}
			}
		} else {
			if options.CPUProfile != "" {
				os.Remove(options.CPUProfile)
				f, err := os.Create(options.CPUProfile)
				if err != nil {
					fmt.Printf("Error opening file for cpuprofile [%s]", err.Error())
				}
				defer f.Close()
				if err := pprof.StartCPUProfile(f); err != nil {
					fmt.Printf("Failed to start cpuprofile [%s]", err.Error())
				}
				defer pprof.StopCPUProfile()
			}

			setGOConfig()
			go startDynamicProfiler()

			log.Debug("mount: foreground enabled")
			err = runPipeline(pipeline, context.Background())
			if err != nil {
				return err
			}

			if options.MemProfile != "" {
				os.Remove(options.MemProfile)
				f, err := os.Create(options.MemProfile)
				if err != nil {
					fmt.Printf("Error opening file for memprofile [%s]", err.Error())
				}
				defer f.Close()
				runtime.GC()
				if err = pprof.WriteHeapProfile(f); err != nil {
					fmt.Printf("Error memory profiling [%s]", err.Error())
				}
			}
		}
		return nil
	},
}

func ignoreFuseOptions(opt string) bool {
	for _, o := range common.FuseIgnoredFlags() {
		// Flags like uid and gid come with value so exact string match is not correct in that case.
		if strings.HasPrefix(opt, o) {
			return true
		}
	}
	return false
}

func parseUmaskOption(raw string) (uint32, error) {
	umask, err := strconv.ParseUint(raw, 8, 32)
	if err != nil {
		return 0, fmt.Errorf("failed to parse umask [%s]", err.Error())
	}
	if umask > 0o777 {
		return 0, fmt.Errorf("failed to parse umask [value out of range: %s]", raw)
	}
	return uint32(umask), nil
}

func runPipeline(pipeline *internal.Pipeline, ctx context.Context) error {
	pid := fmt.Sprintf("%v", os.Getpid())
	common.TransferPipe += "_" + pid
	common.PollingPipe += "_" + pid
	log.Debug(
		"Mount::runPipeline : cloudfuse pid = %v, transfer pipe = %v, polling pipe = %v",
		pid,
		common.TransferPipe,
		common.PollingPipe,
	)

	go startMonitor(os.Getpid())

	err := pipeline.Start(ctx)
	if err != nil {
		log.Err("mount: error unable to start pipeline [%s]", err.Error())
		return fmt.Errorf("unable to start pipeline [%s]", err.Error())
	}

	err = pipeline.Stop()
	if err != nil {
		log.Err("mount: error unable to stop pipeline [%s]", err.Error())
		return fmt.Errorf("unable to stop pipeline [%s]", err.Error())
	}

	return nil
}

func startMonitor(pid int) {
	if common.EnableMonitoring {
		log.Debug("Mount::startMonitor : pid = %v, config-file = %v", pid, options.ConfigFile)
		buf := new(bytes.Buffer)
		rootCmd.SetOut(buf)
		rootCmd.SetErr(buf)
		rootCmd.SetArgs(
			[]string{
				"health-monitor",
				fmt.Sprintf("--pid=%v", pid),
				fmt.Sprintf("--config-file=%s", options.ConfigFile),
			},
		)
		err := rootCmd.Execute()
		if err != nil {
			common.EnableMonitoring = false
			log.Err("Mount::startMonitor : [%s]", err.Error())
		}
	}
}

// cleanupCachePath is a helper function to clean up cache directory for a component that is present in the pipeline.
// componentName: the name of the component (e.g., "file_cache", "block_cache")
func (opt *mountOptions) tempCacheCleanup() error {
	// Check for global cleanup-on-start flag from cli.
	var cleanupOnStart bool
	_ = config.UnmarshalKey("cleanup-on-start", &cleanupOnStart)

	components := []string{"file_cache", "block_cache", "xload"}

	for _, component := range components {
		if common.ComponentInPipeline(options.Components, component) {
			err := cleanupCachePath(component, cleanupOnStart)
			if err != nil {
				return fmt.Errorf("failed to clean up  cache for %s: %v", component, err)
			}
		}
	}

	return nil
}

func cleanupCachePath(componentName string, globalCleanupFlag bool) error {
	// Get the path for the component
	var cachePath string
	_ = config.UnmarshalKey(componentName+".path", &cachePath)

	if cachePath == "" {
		// No path configured for this component
		return nil
	}

	// Check for component-specific cleanup flag
	var componentCleanupFlag bool
	_ = config.UnmarshalKey(componentName+".cleanup-on-start", &componentCleanupFlag)

	// Clean up if either global or component-specific flag is set
	if globalCleanupFlag || componentCleanupFlag {
		if err := common.TempCacheCleanup(cachePath); err != nil {
			return fmt.Errorf(
				"failed to cleanup temp cache path: %s for %s component: %v",
				cachePath,
				componentName,
				err,
			)
		}
	}

	return nil
}

func isLibfuseReadOnlyOption(value string) bool {
	value = strings.TrimSpace(value)
	return value == "ro" || value == "ro=true"
}

// applyLibfuseReadOnlyOption processes read-only before the main libfuse-options
// loop so early checks treat `-o ro` equivalently to `--read-only`.
func applyLibfuseReadOnlyOption(libfuseOpts []string) {
	for _, value := range libfuseOpts {
		if isLibfuseReadOnlyOption(value) {
			config.Set("read-only", "true")
			return
		}
	}
}

// normalizeDistCacheConfig enforces the single-surface UX for distributed_cache:
// it rejects sibling L1 caches (block_cache/file_cache/xload/stream) and
// fans distributed_cache tuning knobs onto block_cache, which is auto-added as
// the L1 for distributed_cache. userComponents is the components list as parsed
// from the config file, before any synthesis or auto-injection.
func normalizeDistCacheConfig(userComponents []string) error {
	// distributed_cache is "wanted" whenever either surface signals it:
	// either it is listed in components:, or a discovery method has been
	// provided via CLI, environment, or YAML. Both surfaces are authoritative,
	// so the incompatible-L1 check below runs whichever one the user chose.
	// This prevents the case where the CLI/YAML/environment
	// distributed_cache signal is silently ignored because a components:
	// pipeline was also configured (e.g. with file_cache), which would
	// otherwise run the sibling L1 with no dist-cache and no error.
	userWantsDistCache := common.ComponentInPipeline(userComponents, "distributed_cache") ||
		options.DistributedCache.isConfigured()
	if !userWantsDistCache {
		return nil
	}

	//readonly check
	var readOnly bool
	if err := config.UnmarshalKey("read-only", &readOnly); err != nil {
		return fmt.Errorf("mount: failed to read read-only flag: %w", err)
	}
	if !readOnly {
		return fmt.Errorf(
			"mount: distributed cache is allowed only for read-only mounts; pass --read-only, -o ro, or set read-only: true in the config file",
		)
	}
	// Reject any sibling L1 cache signal, whether in components: or as a
	// top-level section or changed descendant CLI flag. This must run before
	// fan-out writes legitimate internal block_cache settings below.
	incompatible := []string{"block_cache", "file_cache", "xload", "stream"}
	for _, name := range incompatible {
		if common.ComponentInPipeline(userComponents, name) || config.IsSet(name) {
			return fmt.Errorf(
				"mount: distributed_cache is a single configuration surface, remove %s from components: and any %s: section",
				name,
				name,
			)
		}
	}

	// An explicit components: list skips pipeline synthesis, so a discovery
	// endpoint alone would otherwise be silently ignored.
	if len(userComponents) > 0 && !common.ComponentInPipeline(userComponents, "distributed_cache") {
		return fmt.Errorf(
			"mount: distributed-cache discovery is configured but distributed_cache is missing from components:; add distributed_cache or omit components: to use automatic pipeline selection",
		)
	}

	// Copy user-set knobs onto block_cache; unset keys fall through to
	// block_cache defaults. Round-tripping through string relies on viper's
	// weak-typed coercion when BlockCache reads its config.
	fanout := []struct{ src, dst string }{
		// L1 tuning fanned out to block_cache
		{"distributed_cache.block-size-mb", "block_cache.block-size-mb"},
		{"distributed_cache.mem-size-mb", "block_cache.mem-size-mb"},
		{"distributed_cache.prefetch", "block_cache.prefetch"},
		{"distributed_cache.parallelism", "block_cache.parallelism"},
	}
	for _, m := range fanout {
		if !config.IsSet(m.src) {
			continue
		}
		var v string
		if err := config.UnmarshalKey(m.src, &v); err != nil {
			return fmt.Errorf("mount: failed to read %s: %s", m.src, err.Error())
		}
		config.Set(m.dst, v)
	}
	return nil
}

// injectBlockCacheForDistCache splices block_cache in immediately before
// distributed_cache. No-op if distributed_cache is absent.
func injectBlockCacheForDistCache(components []string) []string {
	distIdx := slices.Index(components, "distributed_cache")
	if distIdx < 0 {
		return components
	}
	out := make([]string, 0, len(components)+1)
	out = append(out, components[:distIdx]...)
	out = append(out, "block_cache")
	out = append(out, components[distIdx:]...)
	return out
}

func setGOConfig() {
	// Ensure we always have more than 1 OS thread running goroutines, since there are issues with having just 1.
	isOnlyOne := runtime.GOMAXPROCS(0) == 1
	if isOnlyOne {
		runtime.GOMAXPROCS(2)
	}

	// Golang's default behaviour is to GC when new objects = (100% of) total of objects surviving previous GC.
	// Set it to lower level so that memory if freed up early
	debug.SetGCPercent(80)
}

func startDynamicProfiler() {
	if !options.DynamicProfiler {
		return
	}

	if options.ProfilerIP == "" {
		// By default enable profiler on 127.0.0.1
		options.ProfilerIP = "localhost"
	}

	if options.ProfilerPort == 0 {
		// This is default go profiler port
		options.ProfilerPort = 6060
	}

	connStr := fmt.Sprintf("%s:%d", options.ProfilerIP, options.ProfilerPort)
	log.Info("Mount::startDynamicProfiler : Staring profiler on [%s]", connStr)

	// To check dynamic profiling info http://<ip>:<port>/debug/pprof
	// for e.g. for default config use http://localhost:6060/debug/pprof
	// Also CLI based profiler can be used
	// e.g. go tool pprof http://localhost:6060/debug/pprof/heap
	//      go tool pprof http://localhost:6060/debug/pprof/profile?seconds=30
	//      go tool pprof http://localhost:6060/debug/pprof/block
	//
	server := &http.Server{
		Addr:         connStr,
		Handler:      nil,
		ReadTimeout:  30 * time.Second,
		WriteTimeout: 30 * time.Second,
		IdleTimeout:  120 * time.Second,
	}
	err := server.ListenAndServe()
	if err != nil {
		log.Err("Mount::startDynamicProfiler : Failed to start dynamic profiler [%s]", err.Error())
	}
}

func init() {
	rootCmd.AddCommand(mountCmd)

	options = mountOptions{}

	mountCmd.PersistentFlags().StringVarP(&options.ConfigFile, "config-file", "c", "",
		"Configures the path for the file where the account credentials are provided. Default is config.yaml in current directory.")
	_ = mountCmd.MarkPersistentFlagFilename("config-file", "yaml", "yml", "aes")
	_ = mountCmd.RegisterFlagCompletionFunc(
		"config-file",
		func(_ *cobra.Command, _ []string, _ string) ([]string, cobra.ShellCompDirective) {
			return []string{"yaml", "yml", "aes"}, cobra.ShellCompDirectiveFilterFileExt
		},
	)

	mountCmd.PersistentFlags().BoolVar(&options.SecureConfig, "secure-config", false,
		"Encrypt auto generated config file for each container")

	mountCmd.PersistentFlags().StringVarP(&options.PassPhrase, "passphrase", "p", "",
		"Password to decrypt config file. Can also be specified by env-variable CLOUDFUSE_SECURE_CONFIG_PASSPHRASE.")

	mountCmd.PersistentFlags().
		String("log-type", "base", "Type of logger to be used by the system. Set to base by default. Allowed values are silent|syslog|base.")
	config.BindPFlag("logging.type", mountCmd.PersistentFlags().Lookup("log-type"))
	_ = mountCmd.RegisterFlagCompletionFunc(
		"log-type",
		func(cmd *cobra.Command, args []string, toComplete string) ([]string, cobra.ShellCompDirective) {
			return []string{
				cobra.CompletionWithDesc("silent", "No logging output"),
				cobra.CompletionWithDesc("base", "Log to file (default)"),
				cobra.CompletionWithDesc("syslog", "Log to system log"),
			}, cobra.ShellCompDirectiveNoFileComp
		},
	)

	// Add a generic cleanup-on-start flag that applies to all cache components
	mountCmd.PersistentFlags().
		Bool("cleanup-on-start", false, "Clear cache directory on startup if not empty for file_cache, block_cache, xload components.")
	config.BindPFlag("cleanup-on-start", mountCmd.PersistentFlags().Lookup("cleanup-on-start"))

	mountCmd.PersistentFlags().String("log-level", "LOG_WARNING",
		"Enables logs written to syslog. Set to LOG_WARNING by default. Allowed values are LOG_OFF|LOG_CRIT|LOG_ERR|LOG_WARNING|LOG_INFO|LOG_DEBUG")
	config.BindPFlag("logging.level", mountCmd.PersistentFlags().Lookup("log-level"))
	_ = mountCmd.RegisterFlagCompletionFunc(
		"log-level",
		func(cmd *cobra.Command, args []string, toComplete string) ([]string, cobra.ShellCompDirective) {
			return []string{
				cobra.CompletionWithDesc("LOG_OFF", "Disable all logging"),
				cobra.CompletionWithDesc("LOG_CRIT", "Critical errors only"),
				cobra.CompletionWithDesc("LOG_ERR", "Errors and above"),
				cobra.CompletionWithDesc("LOG_WARNING", "Warnings and above (default)"),
				cobra.CompletionWithDesc("LOG_INFO", "Info and above"),
				cobra.CompletionWithDesc("LOG_TRACE", "Trace and above"),
				cobra.CompletionWithDesc("LOG_DEBUG", "All messages including debug"),
			}, cobra.ShellCompDirectiveNoFileComp
		},
	)

	mountCmd.PersistentFlags().String("log-file-path",
		common.DefaultLogFilePath, "Configures the path for log files. Default is "+common.DefaultLogFilePath)
	config.BindPFlag("logging.file-path", mountCmd.PersistentFlags().Lookup("log-file-path"))
	_ = mountCmd.MarkPersistentFlagDirname("log-file-path")

	mountCmd.PersistentFlags().Bool("log-goroutine-id",
		false, "Enable logging of goroutine IDs. Default is true for LOG_DEBUG level, false otherwise.")
	config.BindPFlag("logging.goroutine-id", mountCmd.PersistentFlags().Lookup("log-goroutine-id"))

	mountCmd.PersistentFlags().Bool("log-compress",
		false, "Enable gzip compression of rolled-over log files. Only applies to base logger.")
	config.BindPFlag("logging.compress", mountCmd.PersistentFlags().Lookup("log-compress"))

	mountCmd.PersistentFlags().
		BoolP("foreground", "f", false, "Mount the system in foreground mode. Default value false.")
	config.BindPFlag("foreground", mountCmd.PersistentFlags().Lookup("foreground"))

	mountCmd.PersistentFlags().
		Bool("read-only", false, "Mount the system in read only mode. Default value false.")
	config.BindPFlag("read-only", mountCmd.PersistentFlags().Lookup("read-only"))

	mountCmd.Flags().BoolVar(&options.DryRun, "dry-run", false,
		"Test mount configuration, credentials, etc., but don't make any changes to the container or the local file system. Implies foreground.")
	config.BindPFlag("dry-run", mountCmd.Flags().Lookup("dry-run"))

	mountCmd.Flags().
		Bool("lazy-write", false, "Async write to storage container after file handle is closed.")
	config.BindPFlag("lazy-write", mountCmd.Flags().Lookup("lazy-write"))
	mountCmd.Flags().Lookup("lazy-write").Hidden = true

	mountCmd.PersistentFlags().
		String("default-working-dir", "", "Default working directory for storing log files and other cloudfuse information")
	mountCmd.PersistentFlags().Lookup("default-working-dir").Hidden = true
	config.BindPFlag(
		"default-working-dir",
		mountCmd.PersistentFlags().Lookup("default-working-dir"),
	)
	_ = mountCmd.MarkPersistentFlagDirname("default-working-dir")

	mountCmd.Flags().Bool("invalidate-on-sync", true, "Invalidate file/dir on sync/fsync.")
	config.BindPFlag("invalidate-on-sync", mountCmd.Flags().Lookup("invalidate-on-sync"))
	mountCmd.Flags().Lookup("invalidate-on-sync").Hidden = true

	mountCmd.Flags().Bool("pre-mount-validate", true, "Validate cloudfuse is mounted.")
	config.BindPFlag("pre-mount-validate", mountCmd.Flags().Lookup("pre-mount-validate"))
	mountCmd.Flags().Lookup("pre-mount-validate").Hidden = true

	mountCmd.Flags().
		Bool("basic-remount-check", true, "Validate cloudfuse is mounted by reading /etc/mtab.")
	config.BindPFlag("basic-remount-check", mountCmd.Flags().Lookup("basic-remount-check"))
	mountCmd.Flags().Lookup("basic-remount-check").Hidden = true

	mountCmd.Flags().
		BoolVar(&options.EnableRemountSystem, "enable-remount-system", false, "Remount container on server restart. Mount will restart on reboot.")
	config.BindPFlag("enable-remount-system", mountCmd.Flags().Lookup("enable-remount-system"))

	if runtime.GOOS == "windows" {
		mountCmd.Flags().
			BoolVar(&options.EnableRemountUser, "enable-remount-user", false, "Remount container on server restart for current user. Mount will restart on current user log in.")
		config.BindPFlag("enable-remount-user", mountCmd.Flags().Lookup("enable-remount-user"))

		mountCmd.Flags().
			StringVar(&options.PassphrasePipe, "passphrase-pipe", "", "Specifies a named pipe to read the passphrase from.")
		config.BindPFlag("passphrase-pipe", mountCmd.Flags().Lookup("passphrase-pipe"))

		mountCmd.MarkFlagsMutuallyExclusive("passphrase", "passphrase-pipe")
	}

	if runtime.GOOS == "linux" {
		mountCmd.Flags().
			StringVar(&options.ServiceUser, "remount-system-user", "", "User that the service remount will run as.")
		config.BindPFlag("remount-system-user", mountCmd.Flags().Lookup("remount-system-user"))

		// When enabling remount as system on Linux, the service user is required
		mountCmd.MarkFlagsRequiredTogether("enable-remount-system", "remount-system-user")
	}

	mountCmd.PersistentFlags().
		StringSliceVarP(&options.LibfuseOptions, "o", "o", []string{}, "FUSE options.")
	config.BindPFlag("libfuse-options", mountCmd.PersistentFlags().ShorthandLookup("o"))
	mountCmd.PersistentFlags().ShorthandLookup("o").Hidden = true

	mountCmd.PersistentFlags().
		DurationVar(&options.WaitForMount, "wait-for-mount", 5*time.Second, "Let parent process wait for given timeout before exit")

	mountCmd.PersistentFlags().
		Bool("disable-kernel-cache", false, "Disable the kernel cache while retaining Cloudfuse caches. Required when objects can be modified outside Cloudfuse; use attr_cache.timeout-sec to configure attribute freshness.")
	config.BindPFlag(
		"disable-kernel-cache",
		mountCmd.PersistentFlags().Lookup("disable-kernel-cache"),
	)

	config.AttachToFlagSet(mountCmd.PersistentFlags())
	config.AttachFlagCompletions(mountCmd)
	config.AddConfigChangeEventListener(config.ConfigChangeEventHandlerFunc(OnConfigChange))
}
