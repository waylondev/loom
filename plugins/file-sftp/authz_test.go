package main

import (
	"errors"
	"os"
	"testing"

	"github.com/pkg/sftp"
	"github.com/waylondev/loom/sdk/types"
)

// TestFsErrAuthorization 锁死 SFTP 服务端拒绝（code 3）→ AUTHORIZATION_FAILED（ADR-066）。
func TestFsErrAuthorization(t *testing.T) {
	// 最常见的形态：pkg/sftp 把 SSH_FX_PERMISSION_DENIED 归一化成 os.ErrPermission。
	if got := fsErr("file.write", "/tmp/x", os.ErrPermission).(*types.PluginError); got.Code != types.ErrAuthorizationFailed {
		t.Errorf("os.ErrPermission → %s，期望 %s", got.Code, types.ErrAuthorizationFailed)
	}
	// 未被归一化的路径（部分操作直接透出 StatusError）同样要认。
	denied := &sftp.StatusError{Code: uint32(sftp.ErrSSHFxPermissionDenied)}
	if got := fsErr("file.write", "/tmp/x", denied).(*types.PluginError); got.Code != types.ErrAuthorizationFailed {
		t.Errorf("code 3 → %s，期望 %s", got.Code, types.ErrAuthorizationFailed)
	}
	// 不存在（code 2）是普通错误，不是授权。
	noEnt := &sftp.StatusError{Code: uint32(sftp.ErrSSHFxNoSuchFile)}
	if got := fsErr("file.stat", "/tmp/y", noEnt).(*types.PluginError).Code; got != types.ErrGeneric {
		t.Errorf("code 2 → %s，期望 GENERIC", got)
	}
	if got := fsErr("file.list", "/tmp/z", errors.New("EOF")).(*types.PluginError).Code; got != types.ErrGeneric {
		t.Errorf("普通错误 → %s，期望 GENERIC", got)
	}
}
