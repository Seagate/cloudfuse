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

package azstorage

import (
	"fmt"
	"strings"
	"testing"

	"github.com/Seagate/cloudfuse/common"
	"github.com/Seagate/cloudfuse/common/config"
	"github.com/Seagate/cloudfuse/common/log"

	"github.com/Azure/azure-sdk-for-go/sdk/storage/azblob/blockblob"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/suite"
)

type configTestSuite struct {
	suite.Suite
}

func (s *configTestSuite) SetupTest() {
	err := log.SetDefaultLogger("silent", common.LogConfig{Level: common.ELogLevel.LOG_DEBUG()})
	if err != nil {
		panic(fmt.Sprintf("Unable to set silent logger as default: %v", err))
	}
}

func (s *configTestSuite) TestEmptyAccountName() {
	defer config.ResetConfig()
	assert := assert.New(s.T())
	az := &AzStorage{}
	opt := AzStorageOptions{}

	err := ParseAndValidateConfig(az, opt)
	assert.Error(err)
	assert.Contains(err.Error(), "account name not provided")

}

func (s *configTestSuite) TestEmptyAccountType() {
	defer config.ResetConfig()
	assert := assert.New(s.T())
	az := &AzStorage{}
	opt := AzStorageOptions{
		AccountName: "abcd",
	}

	err := ParseAndValidateConfig(az, opt)
	assert.Error(err)
}

func (s *configTestSuite) TestInvalidAccountType() {
	defer config.ResetConfig()
	assert := assert.New(s.T())
	az := &AzStorage{}
	opt := AzStorageOptions{
		AccountName: "abcd",
		AccountType: "abcd",
	}

	err := ParseAndValidateConfig(az, opt)
	assert.Error(err)
	assert.Contains(err.Error(), "invalid account type")

	opt.AccountType = "INVALID_ACC"
	err = ParseAndValidateConfig(az, opt)
	assert.Error(err)
	assert.Contains(err.Error(), "invalid account type")
}

func (s *configTestSuite) TestBlockSize() {
	defer config.ResetConfig()
	assert := assert.New(s.T())
	az := &AzStorage{}
	opt := AzStorageOptions{
		AccountName: "abcd",
		BlockSize:   10,
	}

	err := ParseAndValidateConfig(az, opt)
	assert.Error(err)
	assert.Equal(az.stConfig.blockSize, opt.BlockSize*1024*1024)

	opt.BlockSize = blockblob.MaxStageBlockBytes + 1
	err = ParseAndValidateConfig(az, opt)
	assert.Error(err)
	assert.Contains(err.Error(), "block size is too large")
}

func (s *configTestSuite) TestProtoType() {
	defer config.ResetConfig()
	assert := assert.New(s.T())
	az := &AzStorage{}
	opt := AzStorageOptions{
		AccountName: "abcd",
		Container:   "abcd",
	}

	err := ParseAndValidateConfig(az, opt)
	assert.NoError(err)
	assert.False(az.stConfig.authConfig.UseHTTP)

	opt.AccountType = "adls"
	err = ParseAndValidateConfig(az, opt)
	assert.NoError(err)
	assert.False(az.stConfig.authConfig.UseHTTP)
}

func (s *configTestSuite) TestProxyConfig() {
	defer config.ResetConfig()
	assert := assert.New(s.T())

	az := &AzStorage{}
	opt := AzStorageOptions{
		AccountName: "abcd",
		Container:   "abcd",

		HttpsProxyAddress: "127.0.0.1",
		UseHTTP:           true,
	}
	err := ParseAndValidateConfig(az, opt)
	assert.NoError(err)
	assert.Equal(
		az.stConfig.proxyAddress,
		formatEndpointProtocol(opt.HttpsProxyAddress, opt.UseHTTP),
	)

	opt.HttpsProxyAddress = "https://128.0.0.1:8080/"
	err = ParseAndValidateConfig(az, opt)
	assert.NoError(err)
	assert.Equal(
		az.stConfig.proxyAddress,
		formatEndpointProtocol(opt.HttpsProxyAddress, opt.UseHTTP),
	)

	opt.HttpsProxyAddress = "http://129.0.0.1:8080/"
	err = ParseAndValidateConfig(az, opt)
	assert.NoError(err)
	assert.Equal(
		az.stConfig.proxyAddress,
		formatEndpointProtocol(opt.HttpsProxyAddress, opt.UseHTTP),
	)

	opt.HttpProxyAddress = "130.0.0.1"
	err = ParseAndValidateConfig(az, opt)
	assert.NoError(err)
	assert.Equal(
		az.stConfig.proxyAddress,
		formatEndpointProtocol(opt.HttpProxyAddress, opt.UseHTTP),
	)

	opt.HttpProxyAddress = "http://131.0.0.1:8080/"
	err = ParseAndValidateConfig(az, opt)
	assert.NoError(err)
	assert.Equal(
		az.stConfig.proxyAddress,
		formatEndpointProtocol(opt.HttpProxyAddress, opt.UseHTTP),
	)

	opt.HttpsProxyAddress = ""
	opt.UseHTTP = false

	opt.HttpProxyAddress = "132.0.0.1"
	err = ParseAndValidateConfig(az, opt)
	assert.Error(err)
	assert.Contains(err.Error(), "`http-proxy` Invalid : must set `use-http: true`")

	opt.HttpsProxyAddress = "133.0.0.1"
	err = ParseAndValidateConfig(az, opt)
	assert.NoError(err)
	assert.Equal(
		az.stConfig.proxyAddress,
		formatEndpointProtocol(opt.HttpsProxyAddress, opt.UseHTTP),
	)

	opt.HttpsProxyAddress = "http://134.0.0.1:8080/"
	err = ParseAndValidateConfig(az, opt)
	assert.NoError(err)
	assert.Equal(
		az.stConfig.proxyAddress,
		formatEndpointProtocol(opt.HttpsProxyAddress, opt.UseHTTP),
	)

	opt.HttpsProxyAddress = "https://135.0.0.1:8080/"
	err = ParseAndValidateConfig(az, opt)
	assert.NoError(err)
	assert.Equal(
		az.stConfig.proxyAddress,
		formatEndpointProtocol(opt.HttpsProxyAddress, opt.UseHTTP),
	)
}

func (s *configTestSuite) TestMaxResultsForList() {
	defer config.ResetConfig()
	assert := assert.New(s.T())
	az := &AzStorage{}
	opt := AzStorageOptions{
		AccountName: "abcd",
		Container:   "abcd",
	}

	err := ParseAndValidateConfig(az, opt)
	assert.NoError(err)
	assert.Equal(DefaultMaxResultsForList, az.stConfig.maxResultsForList)

	config.Set(compName+".max-results-for-list", "10")
	opt.MaxResultsForList = 10
	err = ParseAndValidateConfig(az, opt)
	assert.NoError(err)
	assert.Equal(az.stConfig.maxResultsForList, opt.MaxResultsForList)
}

func (s *configTestSuite) TestAuthModeNotSet() {
	defer config.ResetConfig()
	assert := assert.New(s.T())
	az := &AzStorage{}
	opt := AzStorageOptions{
		AccountName: "abcd",
		Container:   "abcd",
	}

	err := ParseAndValidateConfig(az, opt)
	assert.NoError(err)
	assert.Equal(az.stConfig.authConfig.AuthMode, EAuthType.MSI())
}

func (s *configTestSuite) TestAuthModeKey() {
	defer config.ResetConfig()
	assert := assert.New(s.T())
	az := &AzStorage{}
	opt := AzStorageOptions{
		AccountName: "abcd",
		Container:   "abcd",
		AuthMode:    "key"}

	err := ParseAndValidateConfig(az, opt)
	assert.Error(err)
	assert.Equal(az.stConfig.authConfig.AuthMode, EAuthType.KEY())
	assert.Contains(err.Error(), "storage key not provided")

	opt.AccountKey = "abc"
	err = ParseAndValidateConfig(az, opt)
	assert.NoError(err)
	accountKey, _ := az.stConfig.authConfig.AccountKey.Open()
	defer accountKey.Destroy()
	assert.Equal(opt.AccountKey, accountKey.String())
}

func (s *configTestSuite) TestAuthModeSAS() {
	defer config.ResetConfig()
	assert := assert.New(s.T())
	az := &AzStorage{}
	opt := AzStorageOptions{
		AccountName: "abcd",
		Container:   "abcd",
		AuthMode:    "sas",
	}

	err := ParseAndValidateConfig(az, opt)
	assert.Error(err)
	assert.Equal(az.stConfig.authConfig.AuthMode, EAuthType.SAS())
	assert.Contains(err.Error(), "SAS key not provided")

	opt.SaSKey = "abc"
	err = ParseAndValidateConfig(az, opt)
	assert.NoError(err)
}

func (s *configTestSuite) TestAuthModeMSI() {
	defer config.ResetConfig()
	assert := assert.New(s.T())
	az := &AzStorage{}
	opt := AzStorageOptions{
		AccountName: "abcd",
		Container:   "abcd",
		AuthMode:    "msi",
	}

	err := ParseAndValidateConfig(az, opt)
	assert.NoError(err)
	assert.Equal(az.stConfig.authConfig.AuthMode, EAuthType.MSI())

	opt.ApplicationID = "abc"
	err = ParseAndValidateConfig(az, opt)
	assert.NoError(err)
	assert.Equal(az.stConfig.authConfig.AuthMode, EAuthType.MSI())
	assert.Equal(az.stConfig.authConfig.ApplicationID, opt.ApplicationID)
	assert.Empty(az.stConfig.authConfig.ResourceID)

	// test more than one credential passed for msi
	opt.ResourceID = "123"
	err = validateMsiConfig(opt)
	assert.Error(err)
	opt.ApplicationID = ""

	err = ParseAndValidateConfig(az, opt)
	assert.NoError(err)
	assert.Equal(az.stConfig.authConfig.ResourceID, opt.ResourceID)

	opt.ResourceID = ""
	opt.ObjectID = "1234obj"

	err = ParseAndValidateConfig(az, opt)
	assert.NoError(err)
	assert.Equal(az.stConfig.authConfig.ObjectID, opt.ObjectID)
}

func (s *configTestSuite) TestAuthModeSPN() {
	defer config.ResetConfig()
	assert := assert.New(s.T())
	az := &AzStorage{}
	opt := AzStorageOptions{
		AccountName: "abcd",
		Container:   "abcd",
		AuthMode:    "spn",
	}

	err := ParseAndValidateConfig(az, opt)
	assert.Error(err)
	assert.Equal(az.stConfig.authConfig.AuthMode, EAuthType.SPN())
	assert.Contains(
		err.Error(),
		"client ID, tenant ID or client secret, OAuthTokenFilePath, WorkloadIdentityToken not provided",
	)

	opt.ClientID = "abc"
	err = ParseAndValidateConfig(az, opt)
	assert.Error(err)
	assert.Equal(az.stConfig.authConfig.AuthMode, EAuthType.SPN())
	assert.Contains(
		err.Error(),
		"client ID, tenant ID or client secret, OAuthTokenFilePath, WorkloadIdentityToken not provided",
	)

	opt.ClientSecret = "123"
	opt.TenantID = "xyz"
	err = ParseAndValidateConfig(az, opt)
	assert.NoError(err)
	clientSecret, _ := az.stConfig.authConfig.ClientSecret.Open()
	assert.Equal(opt.ClientID, az.stConfig.authConfig.ClientID)
	assert.Equal(opt.ClientSecret, clientSecret.String())
	assert.Equal(opt.TenantID, az.stConfig.authConfig.TenantID)
}

func (s *configTestSuite) TestOtherFlags() {
	defer config.ResetConfig()
	assert := assert.New(s.T())
	az := &AzStorage{}
	opt := AzStorageOptions{
		AccountName: "abcd",
		Container:   "abcd",
		AuthMode:    "sas",

		// opt.SaSKey = "xyz"
		MaxRetries:     10,
		MaxTimeout:     10,
		BackoffTime:    10,
		MaxRetryDelay:  10,
		BlockSize:      5,
		MaxConcurrency: 20,
		DefaultTier:    "hot",
	}

	config.SetBool(compName+".set-content-type", true)
	config.SetBool(compName+".ca-cert-file", true)
	config.SetBool(compName+".debug-libcurl", true)

	err := ParseAndValidateConfig(az, opt)
	assert.Error(err)
	assert.Equal("SAS key not provided", err.Error())
}

func (s *configTestSuite) TestCompressionType() {
	defer config.ResetConfig()
	assert := assert.New(s.T())
	az := &AzStorage{}
	opt := AzStorageOptions{
		AccountName: "abcd",
		Container:   "abcd",
	}

	err := ParseAndValidateConfig(az, opt)
	assert.NoError(err)
	assert.False(az.stConfig.disableCompression)

	opt.DisableCompression = true
	config.SetBool(compName+".disable-compression", true)
	err = ParseAndValidateConfig(az, opt)
	assert.NoError(err)
	assert.True(az.stConfig.disableCompression)

	opt.DisableCompression = false
	config.SetBool(compName+".disable-compression", false)
	err = ParseAndValidateConfig(az, opt)
	assert.NoError(err)
	assert.False(az.stConfig.disableCompression)

}

func (s *configTestSuite) TestSASRefresh() {
	defer config.ResetConfig()
	assert := assert.New(s.T())
	az := &AzStorage{}
	opt := AzStorageOptions{
		AccountName: "abcd",
		Container:   "abcd",
		AuthMode:    "sas",

		SaSKey:         "xyz",
		MaxRetries:     10,
		MaxTimeout:     10,
		BackoffTime:    10,
		MaxRetryDelay:  10,
		BlockSize:      5,
		MaxConcurrency: 20,
		DefaultTier:    "hot",
	}

	config.SetBool(compName+".set-content-type", true)
	config.SetBool(compName+".ca-cert-file", true)
	config.SetBool(compName+".debug-libcurl", true)

	az.storage = &BlockBlob{
		Auth: &azAuthBlobSAS{
			config: azAuthConfig{Endpoint: "abcd:://qreq!@#$%^&*()_)(*&^%$#"},
		},
	}
	err := ParseAndReadDynamicConfig(az, opt, true)
	assert.NoError(err)
}

func (s *configTestSuite) TestRateLimitConfig() {
	defer config.ResetConfig()
	assert := assert.New(s.T())
	az := &AzStorage{}
	opt := AzStorageOptions{}
	opt.AccountName = "abcd"
	opt.Container = "abcd"
	opt.AuthMode = "key"
	opt.AccountKey = "abcd"

	// Test default values (no limit)
	err := ParseAndReadDynamicConfig(az, opt, false)
	assert.NoError(err)
	assert.Equal(int64(-1), az.stConfig.capMbpsRead)
	assert.Equal(int64(-1), az.stConfig.capIOps)

	// Test setting limits
	opt.CapMbpsRead = 100
	opt.CapIOps = 10
	err = ParseAndReadDynamicConfig(az, opt, false)
	assert.NoError(err)
	assert.Equal(int64(100), az.stConfig.capMbpsRead)
	assert.Equal(int64(10), az.stConfig.capIOps)

	// Test setting only one limit
	opt.CapMbpsRead = 200
	opt.CapIOps = 0 // reset to no limit

	err = ParseAndReadDynamicConfig(az, opt, false)
	assert.NoError(err)
	assert.Equal(int64(200), az.stConfig.capMbpsRead)
	assert.Equal(int64(-1), az.stConfig.capIOps)
}

func (s *configTestSuite) TestSkipMountValidationConfig() {
	defer config.ResetConfig()
	assert := assert.New(s.T())

	az := &AzStorage{}
	opt := AzStorageOptions{
		AccountName: "abcd",
		Container:   "abcd",
		AccountType: "block",
	}
	err := ParseAndValidateConfig(az, opt)
	assert.NoError(err)
	assert.False(az.stConfig.skipMountValidation)

	opt.SkipMountValidation = false
	err = ParseAndValidateConfig(az, opt)
	assert.NoError(err)
	assert.False(az.stConfig.skipMountValidation)

	opt.SkipMountValidation = true
	err = ParseAndValidateConfig(az, opt)
	assert.NoError(err)
	assert.True(az.stConfig.skipMountValidation)
	// Account type and auth selection are unchanged by the skip flag.
	assert.Equal(EAccountType.BLOCK(), az.stConfig.authConfig.AccountType)
	assert.Equal(EAuthType.MSI(), az.stConfig.authConfig.AuthMode)
}

func (s *configTestSuite) TestSkipMountValidationRequiresAccountType() {
	defer config.ResetConfig()
	assert := assert.New(s.T())

	az := &AzStorage{}
	opt := AzStorageOptions{
		AccountName:         "abcd",
		Container:           "abcd",
		SkipMountValidation: true,
	}

	err := ParseAndValidateConfig(az, opt)
	assert.EqualError(
		err,
		"account type must be explicitly provided when skip-mount-validation is enabled",
	)
}

func (s *configTestSuite) TestSkipMountValidationYaml() {
	defer config.ResetConfig()
	assert := assert.New(s.T())

	cfg := `
azstorage:
  account-name: abcd
  container: cnt
  type: adls
  mode: sas
  sas: "?sv=2020-08-04&sig=not-a-secret"
  skip-mount-validation: true
`
	err := config.ReadConfigFromReader(strings.NewReader(cfg))
	assert.NoError(err)

	opt := AzStorageOptions{}
	err = config.UnmarshalKey(compName, &opt)
	assert.NoError(err)
	assert.True(opt.SkipMountValidation)

	az := &AzStorage{}
	err = ParseAndValidateConfig(az, opt)
	assert.NoError(err)
	assert.True(az.stConfig.skipMountValidation)
	assert.Equal(EAccountType.ADLS(), az.stConfig.authConfig.AccountType)
	assert.Equal(EAuthType.SAS(), az.stConfig.authConfig.AuthMode)
	sasKey, err := az.stConfig.authConfig.SASKey.Open()
	assert.NoError(err)
	defer sasKey.Destroy()
	assert.NotContains(sasKey.String(), "account-key")
}

func TestConfigTestSuite(t *testing.T) {
	suite.Run(t, new(configTestSuite))
}
