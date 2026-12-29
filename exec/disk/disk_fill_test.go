/*
 * Copyright 2025 The ChaosBlade Authors
 *
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *
 *     http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 */

package disk

import (
	"context"
	"os"
	"strconv"
	"syscall"
	"testing"
)

func statfs(blocks, bfree uint64) *syscall.Statfs_t {
	return &syscall.Statfs_t{Blocks: blocks, Bfree: bfree, Bsize: 4096}
}

func TestFillDeficitBytes(t *testing.T) {
	const bs = 4096
	cases := []struct {
		name    string
		stat    *syscall.Statfs_t
		percent int
		want    int64
		wantErr bool
	}{
		{"percent100 fills all free incl reserved", statfs(1000, 400), 100, 400 * bs, false},
		{"percent80 partial", statfs(1000, 400), 80, 200 * bs, false},
		{"already at target errors", statfs(1000, 400), 60, 0, true},
		{"above target errors", statfs(1000, 400), 50, 0, true},
		{"reserved blocks are fillable not used", statfs(1000, 100), 100, 100 * bs, false},
		{"deficit clamped to free", statfs(1000, 400), 150, 400 * bs, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, err := fillDeficitBytes(c.stat, c.percent)
			if c.wantErr {
				if err == nil {
					t.Fatalf("expected error, got deficit=%d", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected err: %v", err)
			}
			if got != c.want {
				t.Errorf("deficit=%d want=%d", got, c.want)
			}
		})
	}
}

func TestCalculateFileSizePercentNoRoundingHeadroom(t *testing.T) {
	old := getSysStatFunc
	defer func() { getSysStatFunc = old }()
	// free = 30000*4096 = 122880000 B = 117.1875 MB; percent=100 must fill floor(free)=117 MB,
	// leaving <1MB, not the ~0.5% headroom the old %.2f rounding produced.
	getSysStatFunc = func(string) *syscall.Statfs_t { return statfs(100000, 30000) }
	got, err := calculateFileSize(context.Background(), "/app", "", "100", "")
	if err != nil {
		t.Fatalf("unexpected err: %v", err)
	}
	if got != "117" {
		t.Errorf("size=%s want=117", got)
	}
}

func TestCalculateFileSizePercentAlreadyFull(t *testing.T) {
	old := getSysStatFunc
	defer func() { getSysStatFunc = old }()
	getSysStatFunc = func(string) *syscall.Statfs_t { return statfs(1000, 100) } // 90% used
	if _, err := calculateFileSize(context.Background(), "/app", "", "80", ""); err == nil {
		t.Fatal("expected error when usage already >= percent")
	}
}

func TestStopFillOnlyRemovesOwnedFile(t *testing.T) {
	dir := t.TempDir()
	for _, uid := range []string{"", "a", "b"} {
		if err := os.WriteFile(fillFilePath(dir, uid), []byte(uid), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if response := stopFill(dir, "a"); !response.Success {
		t.Fatal(response.Err)
	}
	if _, err := os.Stat(fillFilePath(dir, "a")); !os.IsNotExist(err) {
		t.Fatalf("已销毁文件仍可访问：%v", err)
	}
	if response := stopFill(dir, "a"); response.Success {
		t.Fatal("有旧文件且无法确认归属时不应报告销毁成功")
	}
	for _, uid := range []string{"", "b"} {
		if value, err := os.ReadFile(fillFilePath(dir, uid)); err != nil || string(value) != uid {
			t.Fatalf("其他实验文件被影响：%q, %v", value, err)
		}
	}
	for _, uid := range []string{"", "a", "a"} {
		if response := stopFill(dir, uid); !response.Success {
			t.Fatal(response.Err)
		}
	}
}

func TestOldWorkerCannotWriteReplacement(t *testing.T) {
	dir := t.TempDir()
	name := fillFilePath(dir, "id")
	old, err := os.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer old.Close()
	if !fillFileIsCurrent(old, name) {
		t.Fatal("新打开的文件必须归创建者所有")
	}
	if response := stopFill(dir, "id"); !response.Success {
		t.Fatal(response.Err)
	}
	if err := os.WriteFile(name, []byte("replacement"), 0o600); err != nil {
		t.Fatal(err)
	}
	if fillFileIsCurrent(old, name) {
		t.Fatal("旧维护进程误认了替换文件")
	}
	if err := writeFill(old, name, 0, fillMiB); err != nil {
		t.Fatal(err)
	}
	if info, err := old.Stat(); err != nil || info.Size() != 0 {
		t.Fatalf("撤销后的文件描述符仍被写入：%v, %v", info, err)
	}
	if value, err := os.ReadFile(name); err != nil || string(value) != "replacement" {
		t.Fatalf("替换文件被写入：%q, %v", value, err)
	}
}

func TestStartFillDoesNotOverwriteExistingFile(t *testing.T) {
	dir := t.TempDir()
	name := fillFilePath(dir, "same-id")
	if err := os.WriteFile(name, []byte("first"), 0o600); err != nil {
		t.Fatal(err)
	}
	if response := startFill(context.Background(), "same-id", dir, "3", "", "", false); response.Success {
		t.Fatal("重复创建不能接管已存在的实验文件")
	}
	if value, err := os.ReadFile(name); err != nil || string(value) != "first" {
		t.Fatalf("已有实验文件被修改：%q, %v", value, err)
	}
}

func TestCalculateFileSizeReserveUsesTrueFree(t *testing.T) {
	old := getSysStatFunc
	defer func() { getSysStatFunc = old }()
	// free = 400*4096 = 1638400 B = 1.5625 MB; reserve=1 MB -> fill floor(1.5625-1)=0 MB.
	getSysStatFunc = func(string) *syscall.Statfs_t { return statfs(1000, 400) }
	got, err := calculateFileSize(context.Background(), "/app", "", "", "1")
	if err != nil {
		t.Fatalf("unexpected err: %v", err)
	}
	want := strconv.Itoa(int((400*4096)/(1024*1024) - 1))
	if got != want {
		t.Errorf("size=%s want=%s", got, want)
	}
}
