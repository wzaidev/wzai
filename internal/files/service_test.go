// 本文件覆盖文件服务的核心行为：哈希、大小限制、绑定、读取、租约与清理。
package files

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/maibot/maibot/internal/config"
	"github.com/maibot/maibot/internal/db"
)

// newTestDB 为当前测试打开一个独立的临时数据库。
func newTestDB(t *testing.T) {
	t.Helper()
	require.NoError(t, db.Close())
	_, err := db.OpenAt(filepath.Join(t.TempDir(), "files.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
}

// newTestService 构造一个使用临时目录的文件服务。
func newTestService(t *testing.T, mutate func(*config.FilesConfig)) *Service {
	t.Helper()
	newTestDB(t)
	cfg := config.FilesConfig{
		Enabled:        true,
		StorageDir:     filepath.Join(t.TempDir(), "files"),
		MaxUploadMB:    1,
		RetentionHours: 72,
	}
	if mutate != nil {
		mutate(&cfg)
	}
	service, err := New(cfg)
	require.NoError(t, err)
	t.Cleanup(func() { service.Stop(context.Background()) })
	return service
}

// TestRegisterBytesHashAndRead 验证注册后的 sha256、大小与读取内容一致。
func TestRegisterBytesHashAndRead(t *testing.T) {
	service := newTestService(t, nil)
	content := []byte("hello 世界")
	fileRef, err := service.RegisterBytes("hello.txt", content, "text/plain")
	require.NoError(t, err)
	require.Regexp(t, refPattern, fileRef)

	asset, err := service.Stat(fileRef)
	require.NoError(t, err)
	require.Equal(t, "hello.txt", asset.Name)
	require.Equal(t, int64(len(content)), asset.Size)
	require.Equal(t, "text/plain", asset.MimeType)
	require.Equal(t, StateReady, asset.State)
	require.Equal(t, OriginLocal, asset.Origin)

	digest := sha256.Sum256(content)
	require.Equal(t, hex.EncodeToString(digest[:]), asset.SHA256)

	data, err := service.Read(fileRef)
	require.NoError(t, err)
	require.Equal(t, content, data)

	blob, err := service.blobPath(fileRef)
	require.NoError(t, err)
	_, err = os.Stat(blob)
	require.NoError(t, err)
}

// TestRegisterBytesQuota 验证超过配置上限的文件被拒绝。
func TestRegisterBytesQuota(t *testing.T) {
	service := newTestService(t, func(cfg *config.FilesConfig) { cfg.MaxUploadMB = 1 })
	oversized := make([]byte, (1<<20)+1)
	_, err := service.RegisterBytes("big.bin", oversized, "application/octet-stream")
	require.Error(t, err)
	require.True(t, errors.Is(err, ErrFileTooLarge))
}

// TestRegisterPath 验证从磁盘路径登记文件。
func TestRegisterPath(t *testing.T) {
	service := newTestService(t, nil)
	source := filepath.Join(t.TempDir(), "note.md")
	require.NoError(t, os.WriteFile(source, []byte("# 标题"), 0o644))

	fileRef, err := service.RegisterPath(source)
	require.NoError(t, err)
	asset, err := service.Stat(fileRef)
	require.NoError(t, err)
	require.Equal(t, "note.md", asset.Name)
	require.Equal(t, int64(len("# 标题")), asset.Size)

	data, err := service.Read(fileRef)
	require.NoError(t, err)
	require.Equal(t, "# 标题", string(data))
}

// TestBindSession 验证会话绑定去重与错误处理。
func TestBindSession(t *testing.T) {
	service := newTestService(t, nil)
	fileRef, err := service.RegisterBytes("a.txt", []byte("x"), "text/plain")
	require.NoError(t, err)

	require.NoError(t, service.Bind(fileRef, "sess-1", "msg-1"))
	require.NoError(t, service.Bind(fileRef, "sess-1", "msg-2"))
	require.NoError(t, service.Bind(fileRef, "sess-2", "msg-3"))

	gdb, err := db.Get()
	require.NoError(t, err)
	var count int64
	require.NoError(t, gdb.Model(&db.FileBinding{}).Where("file_ref = ?", fileRef).Count(&count).Error)
	require.Equal(t, int64(2), count, "同一会话只应保留一条绑定")

	require.Error(t, service.Bind(fileRef, "", "msg-4"))
	require.Error(t, service.Bind("not-a-ref", "sess-1", "msg-5"))
}

// TestReadDetectsTampering 验证读取时的 sha256 完整性校验。
func TestReadDetectsTampering(t *testing.T) {
	service := newTestService(t, nil)
	fileRef, err := service.RegisterBytes("a.txt", []byte("original"), "text/plain")
	require.NoError(t, err)

	blob, err := service.blobPath(fileRef)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(blob, []byte("tampered"), 0o644))

	_, err = service.Read(fileRef)
	require.Error(t, err)
	require.Contains(t, err.Error(), "校验失败")
}

// TestStatRejectsInvalidRef 验证非法文件引用被拒绝。
func TestStatRejectsInvalidRef(t *testing.T) {
	service := newTestService(t, nil)
	_, err := service.Stat("../../etc/passwd")
	require.Error(t, err)
	require.True(t, errors.Is(err, ErrDenied))
}

// TestOpenTracksReaders 验证打开读取器时清理不会回收文件。
func TestOpenTracksReaders(t *testing.T) {
	service := newTestService(t, func(cfg *config.FilesConfig) { cfg.RetentionHours = 1 })
	fileRef, err := service.RegisterBytes("a.txt", []byte("hello"), "text/plain")
	require.NoError(t, err)
	// 模拟远程缓存且已过期。
	require.NoError(t, markRemoteExpired(t, fileRef, 7200))

	reader, err := service.Open(fileRef)
	require.NoError(t, err)
	// Open 会刷新访问时间，这里再次把它改为过期，确保只有 open_readers 在阻止清理。
	require.NoError(t, markRemoteExpired(t, fileRef, 7200))
	asset, err := service.Stat(fileRef)
	require.NoError(t, err)
	require.Equal(t, 1, asset.OpenReaders)

	removed, err := service.Cleanup(context.Background(), false)
	require.NoError(t, err)
	require.Zero(t, removed, "存在读取者时不应回收")

	require.NoError(t, reader.Close())
	asset, err = service.Stat(fileRef)
	require.NoError(t, err)
	require.Zero(t, asset.OpenReaders)
}

// TestCleanupHonorsRetention 验证过期远程缓存被回收并回到 remote 状态。
func TestCleanupHonorsRetention(t *testing.T) {
	service := newTestService(t, func(cfg *config.FilesConfig) { cfg.RetentionHours = 1 })
	fileRef, err := service.RegisterBytes("a.txt", []byte("hello"), "text/plain")
	require.NoError(t, err)
	require.NoError(t, markRemoteExpired(t, fileRef, 7200))

	gdb, err := db.Get()
	require.NoError(t, err)
	require.NoError(t, gdb.Create(&db.FileParse{
		FileRef: fileRef, ParserVersion: parserVersion, Encoding: "utf-8", State: "ready", UpdatedAt: nowF(),
	}).Error)

	removed, err := service.Cleanup(context.Background(), false)
	require.NoError(t, err)
	require.Equal(t, 1, removed)

	asset, err := service.Stat(fileRef)
	require.NoError(t, err)
	require.Equal(t, StateRemote, asset.State)
	blob, err := service.blobPath(fileRef)
	require.NoError(t, err)
	_, statErr := os.Stat(blob)
	require.True(t, os.IsNotExist(statErr))

	var parseCount int64
	require.NoError(t, gdb.Model(&db.FileParse{}).Where("file_ref = ?", fileRef).Count(&parseCount).Error)
	require.Zero(t, parseCount)

	removed, err = service.Cleanup(context.Background(), false)
	require.NoError(t, err)
	require.Zero(t, removed)
}

// TestLeaseProtectsFromCleanup 验证租约期内文件不会被清理。
func TestLeaseProtectsFromCleanup(t *testing.T) {
	service := newTestService(t, func(cfg *config.FilesConfig) { cfg.RetentionHours = 1 })
	fileRef, err := service.RegisterBytes("a.txt", []byte("hello"), "text/plain")
	require.NoError(t, err)
	require.NoError(t, markRemoteExpired(t, fileRef, 7200))
	require.NoError(t, service.Lease(fileRef, 300))
	// Lease 会刷新访问时间，这里再次改为过期，确保只有租约在阻止清理。
	require.NoError(t, markRemoteExpired(t, fileRef, 7200))

	removed, err := service.Cleanup(context.Background(), false)
	require.NoError(t, err)
	require.Zero(t, removed)
}

// TestCleanupStartupRemovesOrphans 验证启动清理会删除无主半成品与孤儿 blob。
func TestCleanupStartupRemovesOrphans(t *testing.T) {
	service := newTestService(t, nil)
	fileRef, err := service.RegisterBytes("keep.txt", []byte("keep"), "text/plain")
	require.NoError(t, err)

	orphanPart := filepath.Join(service.Root(), strings.Repeat("a", 32)+".part")
	orphanBlob := filepath.Join(service.Root(), strings.Repeat("b", 32)+".blob")
	require.NoError(t, os.WriteFile(orphanPart, []byte("part"), 0o644))
	require.NoError(t, os.WriteFile(orphanBlob, []byte("blob"), 0o644))

	_, err = service.Cleanup(context.Background(), true)
	require.NoError(t, err)

	_, err = os.Stat(orphanPart)
	require.True(t, os.IsNotExist(err))
	_, err = os.Stat(orphanBlob)
	require.True(t, os.IsNotExist(err))

	kept, err := service.blobPath(fileRef)
	require.NoError(t, err)
	_, err = os.Stat(kept)
	require.NoError(t, err, "已就绪文件不应被清理")
}

// TestEnsureDownloadsRemoteFile 验证回源下载、内容类型嗅探与去重。
func TestEnsureDownloadsRemoteFile(t *testing.T) {
	service := newTestService(t, nil)
	content := []byte("hello 回源")
	hits := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		w.Header().Set("Content-Type", "application/octet-stream")
		_, _ = w.Write(content)
	}))
	defer server.Close()
	service.TrustedOrigins = []string{"http://" + server.Listener.Addr().String()}

	asset, err := service.RegisterRemote("sess-1", "msg-1", "remote.txt", "", 0,
		map[string]any{"url": server.URL}, "source-key-1")
	require.NoError(t, err)
	require.Equal(t, StateRemote, asset.State)

	ready, err := service.Ensure(context.Background(), asset.FileRef)
	require.NoError(t, err)
	require.Equal(t, StateReady, ready.State)
	require.Equal(t, int64(len(content)), ready.Size)
	require.Contains(t, ready.MimeType, "text/plain", "应嗅探出文本内容类型")

	data, err := service.Read(asset.FileRef)
	require.NoError(t, err)
	require.Equal(t, content, data)

	// 再次 Ensure 不应重复下载。
	_, err = service.Ensure(context.Background(), asset.FileRef)
	require.NoError(t, err)
	require.Equal(t, 1, hits)

	// 相同 source_key 应复用同一资产。
	again, err := service.RegisterRemote("sess-2", "msg-2", "remote.txt", "", 0,
		map[string]any{"url": server.URL}, "source-key-1")
	require.NoError(t, err)
	require.Equal(t, asset.FileRef, again.FileRef)
}

// TestEnsureRejectsOversizedDownload 验证回源大小限制会把资产置为 failed。
func TestEnsureRejectsOversizedDownload(t *testing.T) {
	service := newTestService(t, nil)
	service.maxFileBytes = 4
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("0123456789"))
	}))
	defer server.Close()
	service.TrustedOrigins = []string{"http://" + server.Listener.Addr().String()}

	asset, err := service.RegisterRemote("sess-1", "msg-1", "remote.bin", "", 0,
		map[string]any{"url": server.URL}, "source-key-2")
	require.NoError(t, err)

	_, err = service.Ensure(context.Background(), asset.FileRef)
	require.Error(t, err)
	require.True(t, errors.Is(err, ErrFileTooLarge))

	failed, err := service.Stat(asset.FileRef)
	require.NoError(t, err)
	require.Equal(t, StateFailed, failed.State)
	require.Contains(t, failed.Error, "大小限制")
}

// TestStartStopCleanupTask 验证启停周期清理任务不报错。
func TestStartStopCleanupTask(t *testing.T) {
	service := newTestService(t, nil)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	service.Start(ctx)
	service.Stop(ctx)
}

// markRemoteExpired 把本地文件模拟为已过期的远程缓存。
func markRemoteExpired(t *testing.T, fileRef string, ageSeconds int) error {
	t.Helper()
	gdb, err := db.Get()
	if err != nil {
		return err
	}
	return gdb.Model(&db.FileAsset{}).Where("file_ref = ?", fileRef).
		Updates(map[string]any{
			"origin":      OriginRemote,
			"state":       StateReady,
			"accessed_at": nowF() - float64(ageSeconds),
		}).Error
}
