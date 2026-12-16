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

package common

import (
	"bytes"
	"crypto/rand"
	"encoding/base64"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sync"
	"testing"

	"github.com/awnumar/memguard"
	"github.com/prometheus/procfs"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/suite"
)

var home_dir, _ = os.UserHomeDir()

func randomString(length int) string {
	b := make([]byte, length)
	_, err := rand.Read(b)
	if err != nil {
		panic(err)
	}
	return fmt.Sprintf("%x", b)[:length]
}

type utilTestSuite struct {
	suite.Suite
	assert *assert.Assertions
}

func (suite *utilTestSuite) SetupTest() {
	suite.assert = assert.New(suite.T())
}

func TestUtil(t *testing.T) {
	suite.Run(t, new(utilTestSuite))
}

func (suite *utilTestSuite) TestThreadSafeBitmap() {
	var bitmap BitMap64

	start := make(chan bool)
	var wg sync.WaitGroup

	set := func() {
		<-start
		for i := range 100000 {
			bitmap.Set(uint64(i % 64))
		}
	}

	access := func() {
		<-start
		for i := range 100000 {
			bitmap.IsSet(uint64(i % 64))
		}
	}

	_clear := func() {
		<-start
		for i := range 100000 {
			bitmap.Clear(uint64(i % 64))
		}
	}

	resetBitmap := func() {
		<-start
		for range 100000 {
			bitmap.Reset()
		}
	}

	wg.Go(set)
	wg.Go(access)
	wg.Go(_clear)
	wg.Go(resetBitmap)
	close(start)
	wg.Wait()
}

func (suite *utilTestSuite) TestBitmapSetIsSetClear() {
	var bitmap BitMap64

	for i := range uint64(1000) {
		j := i % 64
		ok := bitmap.Set(j)
		// first time setting the bit should return true
		suite.assert.True(ok)
		for k := range uint64(64) {
			if k == j {
				suite.assert.True(bitmap.IsSet(k))
			} else {
				suite.assert.False(bitmap.IsSet(k))
			}
		}

		ok = bitmap.Set(j)
		// Second time setting the bit should return true
		suite.assert.False(ok)

		ok = bitmap.Clear(j)
		// first time clearing the bit should return true
		suite.assert.True(ok)
		suite.assert.False(bitmap.IsSet(j))

		ok = bitmap.Clear(j)
		// second time clearing the bit should return false
		suite.assert.False(ok)
		suite.assert.False(bitmap.IsSet(j))

		for k := range uint64(64) {
			suite.assert.False(bitmap.IsSet(k))
		}
	}
}

func (suite *utilTestSuite) TestBitmapReset() {
	var bitmap BitMap64

	for i := range uint64(64) {
		bitmap.Set(i)
	}

	ok := bitmap.Reset()
	// Reset should return true if any bit was set
	suite.assert.True(ok)

	for i := range uint64(64) {
		suite.assert.False(bitmap.IsSet(i))
	}

	ok = bitmap.Reset()
	// Reset should return false if no bit was set
	suite.assert.False(ok)
}

func (suite *utilTestSuite) TestBitmapIsAnySet() {
	var bitmap BitMap64

	suite.assert.False(bitmap.IsAnySet())
	suite.assert.False(bitmap.IsAnySet(1, 3))

	bitmap.Set(3)
	suite.assert.True(bitmap.IsAnySet(3))
	suite.assert.True(bitmap.IsAnySet(1, 3))
	suite.assert.False(bitmap.IsAnySet(1, 2))

	bitmap.Set(63)
	suite.assert.True(bitmap.IsAnySet(0, 63))

	bitmap.Clear(3)
	suite.assert.False(bitmap.IsAnySet(1, 3))
}

func (suite *utilTestSuite) TestIsMountActiveNoMount() {
	// Only test on Linux
	if runtime.GOOS == "windows" {
		return
	}
	var out bytes.Buffer
	cmd := exec.Command("../cloudfuse", "unmount", "all")
	cmd.Stdout = &out
	err := cmd.Run()
	suite.assert.NoError(err)
	cmd = exec.Command("pidof", "cloudfuse")
	cmd.Stdout = &out
	err = cmd.Run()
	suite.assert.Equal("exit status 1", err.Error())
	res, err := IsMountActive("/mnt/cloudfuse")
	suite.assert.NoError(err)
	suite.assert.False(res)
}

// TODO: Fix broken test
// func (suite *utilTestSuite) TestIsMountActiveTwoMounts() {
// 	var out bytes.Buffer

// 	// Define the file name and the content you want to write
// 	fileName := "config.yaml"

// lbpath := filepath.Join(home_dir, "lbpath")
// err := os.MkdirAll(lbpath, 0777)
// suite.assert.NoError(err)
// defer os.RemoveAll(lbpath)

// 	content := "components:\n" +
// 		"  - libfuse\n" +
// 		"  - loopbackfs\n\n" +
// 		"loopbackfs:\n" +
// 		"  path: " + lbpath + "\n\n"

// mntdir := filepath.Join(home_dir, "mountdir")
// err = os.MkdirAll(mntdir, 0777)
// suite.assert.NoError(err)
// defer os.RemoveAll(mntdir)

// 	dir, err := os.Getwd()
// 	suite.assert.Nil(err)
// 	configFile := filepath.Join(dir, "config.yaml")
// 	// Create or open the file. If it doesn't exist, it will be created.
// 	file, err := os.Create(fileName)
// 	suite.assert.Nil(err)
// 	defer file.Close() // Ensure the file is closed after we're done

// 	// Write the content to the file
// 	_, err = file.WriteString(content)
// 	suite.assert.Nil(err)

// 	err = os.Chdir("..")
// 	suite.assert.Nil(err)

// 	dir, err = os.Getwd()
// 	suite.assert.Nil(err)
// 	binary := filepath.Join(dir, "cloudfuse")
// 	cmd := exec.Command(binary, mntdir, "--config-file", configFile)
// 	cmd.Stdout = &out
// 	err = cmd.Run()
// 	suite.assert.Nil(err)

// 	res, err := IsMountActive(mntdir)
// 	suite.assert.Nil(err)
// 	suite.assert.True(res)

// 	res, err = IsMountActive("/mnt/cloudfuse")
// 	suite.assert.Nil(err)
// 	suite.assert.False(res)

// 	cmd = exec.Command(binary, "unmount", mntdir)
// 	cmd.Stdout = &out
// 	err = cmd.Run()
// 	suite.assert.Nil(err)
// }

func (suite *typesTestSuite) TestDirectoryExists() {
	rand := randomString(8)
	dir := filepath.Join(home_dir, "dir"+rand)
	err := os.MkdirAll(dir, 0777)
	suite.assert.NoError(err)
	defer os.RemoveAll(dir)

	exists := DirectoryExists(dir)
	suite.assert.True(exists)
}

func (suite *typesTestSuite) TestDirectoryDoesNotExist() {
	rand := randomString(8)
	dir := filepath.Join(home_dir, "dir"+rand)

	exists := DirectoryExists(dir)
	suite.assert.False(exists)
}

func (suite *typesTestSuite) TestDecryptBadKey() {
	// Generate a random key
	key := make([]byte, 20)
	_, err := rand.Read(key)
	suite.assert.NoError(err)

	encryptedPassphrase := memguard.NewEnclave(key)

	data := make([]byte, 1024)
	_, err = rand.Read(data)
	suite.assert.NoError(err)

	_, err = DecryptData(data, encryptedPassphrase)
	suite.assert.Error(err)
}

// func (suite *typesTestSuite) TestEncryptBadKeyTooLong() {
// 	// Generate a random key
// 	key := make([]byte, 36)
// 	encodedKey := make([]byte, 48)
// 	rand.Read(key)
// 	base64.StdEncoding.Encode(encodedKey, key)

// 	encryptedPassphrase := memguard.NewEnclave(encodedKey)

// 	data := make([]byte, 1024)
// 	rand.Read(data)

// 	_, err := EncryptData(data, encryptedPassphrase)
// 	suite.assert.Error(err)
// }

func (suite *typesTestSuite) TestDecryptBadKeyTooLong() {
	// Generate a random key
	key := make([]byte, 36)
	encodedKey := make([]byte, 48)
	_, err := rand.Read(key)
	suite.assert.NoError(err)
	base64.StdEncoding.Encode(encodedKey, key)

	encryptedPassphrase := memguard.NewEnclave(encodedKey)

	data := make([]byte, 1024)
	_, err = rand.Read(data)
	suite.assert.NoError(err)

	_, err = DecryptData(data, encryptedPassphrase)
	suite.assert.Error(err)
}

// TODO: Fix flaky tests
// func (suite *typesTestSuite) TestEncryptDecrypt1() {
// 	// Generate a random key
// 	key := make([]byte, 16)
// 	encodedKey := make([]byte, 24)
// 	rand.Read(key)
// 	base64.StdEncoding.Encode(encodedKey, key)

// 	encryptedPassphrase := memguard.NewEnclave(encodedKey)

// 	data := make([]byte, 1024)
// 	rand.Read(data)

// 	cipher, err := EncryptData(data, encryptedPassphrase)
// 	suite.assert.NoError(err)

// 	d, err := DecryptData(cipher, encryptedPassphrase)
// 	suite.assert.NoError(err)
// 	suite.assert.EqualValues(data, d)
// }

// func (suite *typesTestSuite) TestEncryptDecrypt2() {
// 	// Generate a random key
// 	key := make([]byte, 24)
// 	encodedKey := make([]byte, 32)
// 	rand.Read(key)
// 	base64.StdEncoding.Encode(encodedKey, key)

// 	encryptedPassphrase := memguard.NewEnclave(encodedKey)

// 	data := make([]byte, 1024)
// 	rand.Read(data)

// 	cipher, err := EncryptData(data, encryptedPassphrase)
// 	suite.assert.NoError(err)

// 	d, err := DecryptData(cipher, encryptedPassphrase)
// 	suite.assert.NoError(err)
// 	suite.assert.EqualValues(data, d)
// }

// func (suite *typesTestSuite) TestEncryptDecrypt3() {
// 	// Generate a random key
// 	key := make([]byte, 32)
// 	encodedKey := make([]byte, 44)
// 	rand.Read(key)
// 	base64.StdEncoding.Encode(encodedKey, key)

// 	encryptedPassphrase := memguard.NewEnclave(encodedKey)

// 	data := make([]byte, 1024)
// 	rand.Read(data)

// 	cipher, err := EncryptData(data, encryptedPassphrase)
// 	suite.assert.NoError(err)

// 	d, err := DecryptData(cipher, encryptedPassphrase)
// 	suite.assert.NoError(err)
// 	suite.assert.EqualValues(data, d)
// }

func (suite *typesTestSuite) TestEncryptDecrypt4() {
	// Generate a random key
	key := make([]byte, 32)
	_, err := rand.Read(key)
	suite.assert.NoError(err)

	encryptedPassphrase := memguard.NewEnclave(key)

	data := make([]byte, 1024)
	_, err = rand.Read(data)
	suite.assert.NoError(err)

	cipher, err := EncryptData(data, encryptedPassphrase)
	suite.assert.NoError(err)

	d, err := DecryptData(cipher, encryptedPassphrase)
	suite.assert.NoError(err)
	suite.assert.Equal(data, d)
}

func (suite *typesTestSuite) TestEncryptDecrypt5() {
	// Generate a random key
	key := make([]byte, 64)
	_, err := rand.Read(key)
	suite.assert.NoError(err)

	encryptedPassphrase := memguard.NewEnclave(key)

	data := make([]byte, 1024)
	_, err = rand.Read(data)
	suite.assert.NoError(err)

	cipher, err := EncryptData(data, encryptedPassphrase)
	suite.assert.NoError(err)

	d, err := DecryptData(cipher, encryptedPassphrase)
	suite.assert.NoError(err)
	suite.assert.Equal(data, d)
}

func (suite *utilTestSuite) TestMonitorCfs() {
	monitor := MonitorCfs()
	suite.assert.False(monitor)
}

func (suite *utilTestSuite) TestExpandPath() {
	homeDir, err := os.UserHomeDir()
	if err != nil {
		return
	}
	homeDir = JoinUnixFilepath(homeDir)

	pwd, err := os.Getwd()
	if err != nil {
		return
	}
	pwd = JoinUnixFilepath(pwd)

	path := "~/a/b/c/d"
	expandedPath := ExpandPath(path)
	suite.assert.NotEqual(expandedPath, path)
	suite.assert.Contains(expandedPath, path[2:])
	suite.assert.Contains(expandedPath, homeDir)

	path = "$HOME/a/b/c/d"
	expandedPath = ExpandPath(path)
	suite.assert.NotEqual(expandedPath, path)
	suite.assert.Contains(expandedPath, path[5:])
	suite.assert.Contains(expandedPath, homeDir)

	path = "/a/b/c/d"
	expandedPath = ExpandPath(path)
	if runtime.GOOS != "windows" {
		suite.assert.Equal(expandedPath, path)
	}

	path = "./a"
	expandedPath = ExpandPath(path)
	suite.assert.NotEqual(expandedPath, path)
	suite.assert.Contains(expandedPath, pwd)

	path = "./a/../a/b/c/d/../../../a/b/c/d/.././a"
	expandedPath = ExpandPath(path)
	suite.assert.NotEqual(expandedPath, path)
	suite.assert.Contains(expandedPath, pwd)

	path = "~/a/../$HOME/a/b/c/d/../../../a/b/c/d/.././a"
	expandedPath = ExpandPath(path)
	suite.assert.NotEqual(expandedPath, path)
	suite.assert.Contains(expandedPath, homeDir)

	path = "$HOME/a/b/c/d/../../../a/b/c/d/.././a"
	expandedPath = ExpandPath(path)
	suite.assert.NotEqual(expandedPath, path)
	suite.assert.Contains(expandedPath, homeDir)

	path = "/$HOME/a/b/c/d/../../../a/b/c/d/.././a"
	expandedPath = ExpandPath(path)
	suite.assert.NotEqual(expandedPath, path)
	suite.assert.Contains(expandedPath, homeDir)

	path = ""
	expandedPath = ExpandPath(path)
	suite.assert.Equal(expandedPath, path)

	path = "$HOME/.cloudfuse/config_$web.yaml"
	expandedPath = ExpandPath(path)
	suite.assert.NotEqual(expandedPath, path)
	suite.assert.Contains(path, "$web")

	path = "$HOME/.cloudfuse/$web"
	expandedPath = ExpandPath(path)
	suite.assert.NotEqual(expandedPath, path)
	suite.assert.Contains(path, "$web")
}

func (suite *utilTestSuite) TestExpandPathDriveLetter() {
	path := "D:"
	expandedPath := ExpandPath(path)
	suite.assert.Equal(path, expandedPath)

	path = "x:"
	expandedPath = ExpandPath(path)
	suite.assert.Equal(path, expandedPath)
}

func (suite *utilTestSuite) TestIsDriveLetter() {
	path := "D:"
	match := IsDriveLetter(path)
	suite.assert.True(match)

	path = "x:"
	match = IsDriveLetter(path)
	suite.assert.True(match)

	path = "D"
	match = IsDriveLetter(path)
	suite.assert.False(match)

	path = "C/folder"
	match = IsDriveLetter(path)
	suite.assert.False(match)

	path = "C:\\Users"
	match = IsDriveLetter(path)
	suite.assert.False(match)
}

func (suite *utilTestSuite) TestGetUSage() {
	pwd, err := os.Getwd()
	if err != nil {
		return
	}

	dirName := filepath.Join(pwd, "util_test")
	err = os.Mkdir(dirName, 0777)
	suite.assert.NoError(err)

	data := make([]byte, 1024*1024)
	err = os.WriteFile(dirName+"/1.txt", data, 0777)
	suite.assert.NoError(err)

	err = os.WriteFile(dirName+"/2.txt", data, 0777)
	suite.assert.NoError(err)

	usage, err := GetUsage(dirName)
	suite.assert.NoError(err)
	suite.assert.GreaterOrEqual(int(usage), 2*MbToBytes)
	suite.assert.LessOrEqual(int(usage), 4*MbToBytes)

	_ = os.RemoveAll(dirName)
}

func (suite *utilTestSuite) TestDirectoryCleanup() {
	dirName := "./TestDirectoryCleanup"

	// Directory does not exists
	exists := DirectoryExists(dirName)
	suite.assert.False(exists)

	err := TempCacheCleanup(dirName)
	suite.assert.NoError(err)

	// Directory exists but is empty
	_ = os.MkdirAll(dirName, 0777)
	exists = DirectoryExists(dirName)
	suite.assert.True(exists)

	empty := IsDirectoryEmpty(dirName)
	suite.assert.True(empty)

	err = TempCacheCleanup(dirName)
	suite.assert.NoError(err)

	// Directory exists and is not empty
	_ = os.MkdirAll(dirName+"/A", 0777)
	exists = DirectoryExists(dirName)
	suite.assert.True(exists)

	empty = IsDirectoryEmpty(dirName)
	suite.assert.False(empty)

	err = TempCacheCleanup(dirName)
	suite.assert.NoError(err)

	_ = os.RemoveAll(dirName)
}

func (suite *utilTestSuite) TestWriteToFile() {
	homeDir, err := os.UserHomeDir()
	if err != nil {
		fmt.Println("Error getting home directory:", err)
		return
	}
	filePath := fmt.Sprintf("test_%s.txt", randomString(8))
	content := "Hello World"
	filePath = filepath.Join(homeDir, filePath)

	defer os.Remove(filePath)

	err = WriteToFile(filePath, content, WriteToFileOptions{})
	suite.assert.NoError(err)

	// Check if file exists
	suite.assert.FileExists(filePath)

	// Check the content of the file
	data, err := os.ReadFile(filePath)
	suite.assert.NoError(err)
	suite.assert.Equal(content, string(data))
}

func (suite *utilTestSuite) TestCRC64() {
	data := []byte("Hello World")
	crc := GetCRC64(data, len(data))

	data = []byte("Hello World!")
	crc1 := GetCRC64(data, len(data))

	suite.assert.NotEqual(crc, crc1)
}

func (suite *utilTestSuite) TestIsValidObjectNameValid() {
	validNames := []string{
		"",
		"file",
		"dir/file",
		"a/b/c/file.txt",
		"a/./b",
		".hidden",
		"file with spaces",
		"a..b",
		"..file",
		"file..",
	}

	for _, name := range validNames {
		suite.assert.True(IsValidObjectName(name), "expected %q to be valid", name)
	}
}

func (suite *utilTestSuite) TestIsValidObjectNameInvalid() {
	invalidNames := []string{
		"..",
		"../file",
		"../../etc/crontab",
		"a/../../escape",
		"a/b/../../../escape",
		"/etc/crontab",
		"/absolute",
		`../dir\file`,
	}

	for _, name := range invalidNames {
		suite.assert.False(IsValidObjectName(name), "expected %q to be invalid", name)
	}
}

// TestIsValidObjectNameBackslash verifies that names containing a backslash are rejected.
// Azure Storage treats '\' as '/', so `dir\file` would be stored as dir/file and
// `..\..\etc\crontab` would resolve outside the mount root.
func (suite *utilTestSuite) TestIsValidObjectNameBackslash() {
	invalidNames := []string{
		`\`,
		`dir\file`,
		`PRQ\STUV`,
		`..\..\etc\crontab`,
		`..\container-b\file`,
		`a/b\c`,
		`\leading`,
		`trailing\`,
	}

	for _, name := range invalidNames {
		suite.assert.False(IsValidObjectName(name), "expected %q to be invalid", name)
	}
}

func (suite *utilTestSuite) TestGetMD5() {
	assert := assert.New(suite.T())

	f, err := os.Create("abc.txt")
	assert.NoError(err)

	_, err = f.Write([]byte(randomString(50)))
	assert.NoError(err)

	f.Close()

	f, err = os.Open("abc.txt")
	assert.NoError(err)

	md5Sum, err := GetMD5(f)
	assert.NoError(err)
	assert.NotZero(md5Sum)

	f.Close()
	os.Remove("abc.txt")
}

func (suite *utilTestSuite) TestComponentExists() {
	components := []string{
		"component1",
		"component2",
		"component3",
	}

	exists := ComponentInPipeline(components, "component1")
	suite.True(exists)

	exists = ComponentInPipeline(components, "component4")
	suite.False(exists)

}

func (suite *utilTestSuite) TestValidatePipeline() {
	err := ValidatePipeline([]string{"libfuse", "file_cache", "block_cache", "azstorage"})
	suite.Error(err)

	err = ValidatePipeline([]string{"libfuse", "file_cache", "xload", "azstorage"})
	suite.Error(err)

	err = ValidatePipeline([]string{"libfuse", "block_cache", "xload", "azstorage"})
	suite.Error(err)

	err = ValidatePipeline([]string{"libfuse", "file_cache", "block_cache", "xload", "azstorage"})
	suite.Error(err)

	err = ValidatePipeline([]string{"libfuse", "file_cache", "tiered_storage", "azstorage"})
	suite.Error(err)

	err = ValidatePipeline([]string{"libfuse", "block_cache", "tiered_storage", "azstorage"})
	suite.Error(err)

	err = ValidatePipeline([]string{"libfuse", "xload", "tiered_storage", "azstorage"})
	suite.Error(err)

	err = ValidatePipeline([]string{"libfuse", "file_cache", "azstorage"})
	suite.NoError(err)

	err = ValidatePipeline([]string{"libfuse", "block_cache", "azstorage"})
	suite.NoError(err)

	err = ValidatePipeline([]string{"libfuse", "xload", "attr_cache", "azstorage"})
	suite.NoError(err)

	err = ValidatePipeline(
		[]string{"libfuse", "block_cache", "distributed_cache", "attr_cache", "azstorage"},
	)
	suite.NoError(err)

	err = ValidatePipeline(
		[]string{"libfuse", "block_cache", "distributed_cache", "attr_cache", "s3storage"},
	)
	suite.ErrorContains(err, "only supported with azstorage")

	err = ValidatePipeline([]string{"libfuse", "tiered_storage", "attr_cache", "azstorage"})
	suite.NoError(err)
}

func (suite *utilTestSuite) TestUpdatePipeline() {
	pipeline := UpdatePipeline([]string{"libfuse", "file_cache", "azstorage"}, "xload")
	suite.NotNil(pipeline)
	suite.False(ComponentInPipeline(pipeline, "file_cache"))
	suite.Equal([]string{"libfuse", "xload", "azstorage"}, pipeline)

	pipeline = UpdatePipeline([]string{"libfuse", "block_cache", "azstorage"}, "xload")
	suite.NotNil(pipeline)
	suite.False(ComponentInPipeline(pipeline, "block_cache"))
	suite.Equal([]string{"libfuse", "xload", "azstorage"}, pipeline)

	pipeline = UpdatePipeline([]string{"libfuse", "file_cache", "azstorage"}, "block_cache")
	suite.NotNil(pipeline)
	suite.False(ComponentInPipeline(pipeline, "file_cache"))
	suite.Equal([]string{"libfuse", "block_cache", "azstorage"}, pipeline)

	pipeline = UpdatePipeline([]string{"libfuse", "xload", "azstorage"}, "block_cache")
	suite.NotNil(pipeline)
	suite.False(ComponentInPipeline(pipeline, "xload"))
	suite.Equal([]string{"libfuse", "block_cache", "azstorage"}, pipeline)

	pipeline = UpdatePipeline([]string{"libfuse", "xload", "azstorage"}, "xload")
	suite.NotNil(pipeline)
	suite.Equal([]string{"libfuse", "xload", "azstorage"}, pipeline)
}

func TestPrettyOpenFlags(t *testing.T) {
	tests := []struct {
		name string
		flag int
		want string
	}{
		{
			name: "read only",
			flag: os.O_RDONLY,
			want: "[O_RDONLY]",
		},
		{
			name: "write only",
			flag: os.O_WRONLY,
			want: "[O_WRONLY]",
		},
		{
			name: "read write",
			flag: os.O_RDWR,
			want: "[O_RDWR]",
		},
		{
			name: "rdwr create trunc",
			flag: os.O_RDWR | os.O_CREATE | os.O_TRUNC,
			// access first, then flags in flagNames order
			want: "[O_RDWR | O_CREATE | O_TRUNC]",
		},
		{
			name: "wronly append",
			flag: os.O_WRONLY | os.O_APPEND,
			want: "[O_WRONLY | O_APPEND]",
		},
		{
			name: "rdwr append create excl sync trunc",
			flag: os.O_RDWR | os.O_APPEND | os.O_CREATE | os.O_EXCL | os.O_SYNC | os.O_TRUNC,
			want: "[O_RDWR | O_APPEND | O_CREATE | O_EXCL | O_SYNC | O_TRUNC]",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := PrettyOpenFlags(tt.flag)
			if got != tt.want {
				t.Fatalf("PrettyOpenFlags(%#x) = %q, want %q", tt.flag, got, tt.want)
			}
		})
	}
}

// TestGetGoroutineIDBasic validates that GetGoroutineID returns a non-zero, stable goroutine id within
// the same goroutine.
func (suite *utilTestSuite) TestGetGoroutineIDBasic() {
	gid1 := GetGoroutineID()
	suite.Positive(gid1)
	gid2 := GetGoroutineID()
	suite.Equal(gid1, gid2, "goroutine id should be stable within same goroutine")
}

// TestGetGoroutineIDParallel validates that concurrently obtained goroutine IDs are unique
// for live goroutines.
func (suite *utilTestSuite) TestGetGoroutineIDParallel() {
	const workers = 10
	idsCh := make(chan uint64, workers)
	var wg sync.WaitGroup

	for range workers {
		wg.Go(func() {
			idsCh <- GetGoroutineID()
		})
	}

	wg.Wait()
	close(idsCh)

	idMap := make(map[uint64]struct{}, workers)
	for id := range idsCh {
		suite.Positive(id)
		idMap[id] = struct{}{}
	}

	suite.Len(idMap, workers, "expected unique goroutine ids equal to workers")
}

func (suite *utilTestSuite) TestGetAvailableMemoryBytesFromMeminfoFallback() {
	availableMemory := uint64(1024)
	freeMemory := uint64(512)

	actual, err := getAvailableMemoryBytesFromMeminfo(procfs.Meminfo{
		MemAvailableBytes: &availableMemory,
		MemFreeBytes:      &freeMemory,
	})
	suite.assert.NoError(err)
	suite.assert.Equal(availableMemory, actual)

	actual, err = getAvailableMemoryBytesFromMeminfo(procfs.Meminfo{
		MemFreeBytes: &freeMemory,
	})
	suite.assert.NoError(err)
	suite.assert.Equal(freeMemory, actual)

	zeroMemory := uint64(0)
	actual, err = getAvailableMemoryBytesFromMeminfo(procfs.Meminfo{
		MemAvailableBytes: &zeroMemory,
		MemFreeBytes:      &freeMemory,
	})
	suite.assert.NoError(err)
	suite.assert.Equal(freeMemory, actual)

	actual, err = getAvailableMemoryBytesFromMeminfo(procfs.Meminfo{
		MemAvailableBytes: &zeroMemory,
		MemFreeBytes:      &zeroMemory,
	})
	suite.assert.Error(err)
	suite.assert.Equal(uint64(0), actual)
}
