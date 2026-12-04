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
	"io"
	"os"
	"testing"

	"github.com/Seagate/cloudfuse/common"
	"github.com/Seagate/cloudfuse/common/config"
	"github.com/spf13/viper"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const mountAllDistCacheErr = "mount all isn't supported with distributed cache; mount each container separately"

func TestMountAllRejectsDistributedCache(t *testing.T) {
	const discovery = "distributed_cache:\n  discovery-endpoint: discovery:9065\n"

	tests := []struct {
		name          string
		yaml          string
		env           string
		serverList    string
		configFile    bool
		defaultConfig bool
		allowed       bool
	}{
		{
			name:       "components",
			yaml:       "components: [libfuse, distributed_cache, azstorage]\n",
			configFile: true,
		},
		{name: "discovery YAML", yaml: discovery, configFile: true},
		{name: "default config file", yaml: discovery, configFile: true, defaultConfig: true},
		{name: "read-only config", yaml: "read-only: true\n" + discovery, configFile: true},
		{
			name:       "server list YAML",
			yaml:       "distributed_cache:\n  server-list: cache:9065\n",
			configFile: true,
		},
		{name: "discovery environment with config", env: "discovery:9065", configFile: true},
		{name: "server list environment with config", serverList: "cache:9065", configFile: true},
		{name: "discovery environment without config", env: "discovery:9065"},
		{name: "server list environment without config", serverList: "cache:9065"},
		{
			name:       "conflicting file cache config",
			yaml:       discovery + "file_cache:\n  path: /user-cache\n",
			configFile: true,
		},
		{
			name:       "file cache config allowed",
			yaml:       "components: [libfuse, file_cache, azstorage]\n",
			configFile: true,
			allowed:    true,
		},
		{
			name:       "tuning alone allowed",
			yaml:       "distributed_cache:\n  block-size-mb: 32\n",
			configFile: true,
			allowed:    true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			oldOptions := options
			viper.Reset()
			t.Cleanup(func() {
				viper.Reset()
				options = oldOptions
			})
			t.Setenv("DISTRIBUTED_CACHE_DISCOVERY_ENDPOINT", tc.env)
			if tc.env == "" {
				require.NoError(t, os.Unsetenv("DISTRIBUTED_CACHE_DISCOVERY_ENDPOINT"))
			}
			t.Setenv("DISTRIBUTED_CACHE_SERVER_LIST", tc.serverList)
			if tc.serverList == "" {
				require.NoError(t, os.Unsetenv("DISTRIBUTED_CACHE_SERVER_LIST"))
			}

			t.Chdir(t.TempDir())
			options = mountOptions{}
			if tc.configFile {
				options.ConfigFile = "input.yaml"
				if tc.defaultConfig {
					options.ConfigFile = common.DefaultConfigFilePath
				}
				require.NoError(t, os.WriteFile(options.ConfigFile, []byte(tc.yaml), 0600))
				if tc.defaultConfig {
					options.ConfigFile = ""
				}
			}

			err := processCommand(io.Discard, io.Discard)
			if tc.allowed {
				if err != nil {
					assert.NotEqual(
						t,
						mountAllDistCacheErr,
						err.Error(),
						"ordinary mounts must reach normal validation",
					)
				}
			} else {
				require.EqualError(t, err, mountAllDistCacheErr)
			}
			assert.False(
				t,
				config.IsSet("mount-all-containers"),
				"reject before container listing and child generation",
			)
		})
	}
}
