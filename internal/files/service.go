// 本文件对应 Python 版 src/files/service.py（FileService + FileStore 的对外接口）：
// 文件注册、会话绑定、读取/打开、回源下载状态机、租约与周期清理。
package files

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"gorm.io/gorm"

	"github.com/maibot/maibot/internal/common/async"
	"github.com/maibot/maibot/internal/common/logger"
	"github.com/maibot/maibot/internal/config"
	"github.com/maibot/maibot/internal/db"
	"github.com/maibot/maibot/internal/paths"
)

// Service 是文件服务，对应 Python 版 FileService 与 FileStore 的组合：
// Python 版把同步的字节存储放在 FileStore、把异步编排放在 FileService，
// Go 版合并为一个类型，方法本身即线程安全。
type Service struct {
	cfg          config.FilesConfig
	root         string
	maxFileBytes int64
	log          *logger.Logger
	client       *http.Client

	// TrustedOrigins 是可信回源来源（形如 http://host:port），
	// 对应 Python 版 files.trusted_download_origins：命中时跳过公网 IP 校验。
	// 应在发起回源前设置。
	TrustedOrigins []string

	readerMu  sync.Mutex
	openCount int

	transferMu      sync.Mutex
	activeTransfers int

	managerMu sync.Mutex
	manager   *async.Manager
}

// New 创建文件服务，对应 Python 版 get_file_service() 的构造部分。
// cfg.StorageDir 为空时使用 data/files（相对实例根目录）；相对路径一律相对实例根目录解析。
func New(cfg config.FilesConfig) (*Service, error) {
	if cfg.MaxUploadMB <= 0 {
		cfg.MaxUploadMB = DefaultMaxUploadMiB
	}
	if cfg.RetentionHours <= 0 {
		cfg.RetentionHours = DefaultRetentionHours
	}
	dir := strings.TrimSpace(cfg.StorageDir)
	if dir == "" {
		dir = DefaultStorageDir
	}
	if !filepath.IsAbs(dir) {
		dir = filepath.Join(paths.InstanceRoot(), dir)
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, fmt.Errorf("创建文件存储目录失败: %w", err)
	}
	return &Service{
		cfg:          cfg,
		root:         dir,
		maxFileBytes: int64(cfg.MaxUploadMB) << 20,
		log:          logger.Get("files"),
		client:       &http.Client{},
	}, nil
}

// Root 返回实际使用的存储目录（便于测试与诊断）。
func (s *Service) Root() string { return s.root }

// Enabled 对应 Python 版 files_enabled()：文件能力总开关。
func (s *Service) Enabled() bool { return s.cfg.Enabled }

// RegisterBytes 以字节内容登记一个本地文件，返回 file_ref。
// 对应 Python 版 service.create：一次写入 → 哈希 → 置 ready。
func (s *Service) RegisterBytes(name string, data []byte, mime string) (string, error) {
	if !s.cfg.Enabled {
		return "", fmt.Errorf("%w: 文件服务已关闭", ErrDenied)
	}
	name, err := normalizeName(name)
	if err != nil {
		return "", err
	}
	if int64(len(data)) > s.maxFileBytes {
		return "", fmt.Errorf("%w: 文件超过 %d MiB 限制", ErrFileTooLarge, s.cfg.MaxUploadMB)
	}
	fileRef, err := newFileRef()
	if err != nil {
		return "", err
	}
	digest, size, err := s.writeAtomic(fileRef, data)
	if err != nil {
		return "", err
	}
	now := nowF()
	asset := db.FileAsset{
		FileRef:    fileRef,
		Name:       name,
		MimeType:   normalizeMime(mime),
		Size:       size,
		SHA256:     digest,
		Origin:     OriginLocal,
		State:      StateReady,
		Source:     "{}",
		CreatedAt:  now,
		AccessedAt: now,
	}
	gdb, err := db.Get()
	if err != nil {
		_ = s.removeBlob(fileRef)
		return "", err
	}
	if err := gdb.Create(&asset).Error; err != nil {
		_ = s.removeBlob(fileRef)
		return "", fmt.Errorf("登记文件资产失败: %w", err)
	}
	return fileRef, nil
}

// RegisterPath 从磁盘路径登记文件（复制进存储目录并计算 sha256）。
// 对应 Python 版上传流程（begin_upload → append → finish）的本地文件快速通道。
func (s *Service) RegisterPath(path string) (string, error) {
	if !s.cfg.Enabled {
		return "", fmt.Errorf("%w: 文件服务已关闭", ErrDenied)
	}
	info, err := os.Stat(path)
	if err != nil {
		return "", fmt.Errorf("%w: 无法读取文件 %s", ErrNotFound, path)
	}
	if info.IsDir() {
		return "", fmt.Errorf("%w: 不能登记目录", ErrDenied)
	}
	if info.Size() > s.maxFileBytes {
		return "", fmt.Errorf("%w: 文件超过 %d MiB 限制", ErrFileTooLarge, s.cfg.MaxUploadMB)
	}
	name, err := normalizeName(filepath.Base(path))
	if err != nil {
		return "", err
	}
	fileRef, err := newFileRef()
	if err != nil {
		return "", err
	}
	part, err := s.partPath(fileRef)
	if err != nil {
		return "", err
	}
	source, err := os.Open(path)
	if err != nil {
		return "", fmt.Errorf("打开源文件失败: %w", err)
	}
	defer source.Close()
	target, err := os.OpenFile(part, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		return "", fmt.Errorf("创建临时文件失败: %w", err)
	}
	digest := sha256.New()
	size, copyErr := io.Copy(io.MultiWriter(target, digest), source)
	closeErr := target.Close()
	if copyErr != nil {
		_ = os.Remove(part)
		return "", fmt.Errorf("复制文件失败: %w", copyErr)
	}
	if closeErr != nil {
		_ = os.Remove(part)
		return "", fmt.Errorf("关闭临时文件失败: %w", closeErr)
	}
	blob, err := s.blobPath(fileRef)
	if err != nil {
		_ = os.Remove(part)
		return "", err
	}
	if err := os.Rename(part, blob); err != nil {
		_ = os.Remove(part)
		return "", fmt.Errorf("提交文件失败: %w", err)
	}
	now := nowF()
	asset := db.FileAsset{
		FileRef:    fileRef,
		Name:       name,
		MimeType:   "application/octet-stream",
		Size:       size,
		SHA256:     hex.EncodeToString(digest.Sum(nil)),
		Origin:     OriginLocal,
		State:      StateReady,
		Source:     "{}",
		CreatedAt:  now,
		AccessedAt: now,
	}
	gdb, err := db.Get()
	if err != nil {
		_ = s.removeBlob(fileRef)
		return "", err
	}
	if err := gdb.Create(&asset).Error; err != nil {
		_ = s.removeBlob(fileRef)
		return "", fmt.Errorf("登记文件资产失败: %w", err)
	}
	return fileRef, nil
}

// RegisterRemote 登记一条远程文件（状态 remote，尚未落地），
// 对应 Python 版 FileStore.register_remote：按 source_key 去重并建立会话绑定。
func (s *Service) RegisterRemote(sessionID, messageID, name, mime string, size int64, source map[string]any, sourceKey string) (*db.FileAsset, error) {
	if strings.TrimSpace(sessionID) == "" {
		return nil, fmt.Errorf("%w: 缺少会话标识", ErrDenied)
	}
	if strings.TrimSpace(sourceKey) == "" {
		return nil, fmt.Errorf("%w: 缺少文件来源标识", ErrDenied)
	}
	name, err := normalizeName(name)
	if err != nil {
		return nil, err
	}
	if size < 0 {
		size = 0
	}
	sourceJSON := "{}"
	if source != nil {
		encoded, err := json.Marshal(source)
		if err != nil {
			return nil, fmt.Errorf("序列化文件来源失败: %w", err)
		}
		sourceJSON = string(encoded)
	}
	now := nowF()
	gdb, err := db.Get()
	if err != nil {
		return nil, err
	}
	var asset db.FileAsset
	err = gdb.Transaction(func(tx *gorm.DB) error {
		findErr := tx.First(&asset, "source_key = ?", sourceKey).Error
		if findErr != nil && !db.IsNotFound(findErr) {
			return findErr
		}
		if findErr != nil {
			fileRef, err := newFileRef()
			if err != nil {
				return err
			}
			asset = db.FileAsset{
				FileRef:    fileRef,
				Name:       name,
				MimeType:   normalizeMime(mime),
				Size:       size,
				Origin:     OriginRemote,
				State:      StateRemote,
				Source:     sourceJSON,
				SourceKey:  &sourceKey,
				CreatedAt:  now,
				AccessedAt: now,
			}
			if err := tx.Create(&asset).Error; err != nil {
				return err
			}
		}
		if asset.State == StateDeleted {
			return fmt.Errorf("%w: 文件已被管理员删除", ErrNotFound)
		}
		var count int64
		if err := tx.Model(&db.FileBinding{}).
			Where("file_ref = ? AND session_id = ?", asset.FileRef, sessionID).
			Count(&count).Error; err != nil {
			return err
		}
		if count == 0 {
			return tx.Create(&db.FileBinding{
				FileRef:   asset.FileRef,
				SessionID: sessionID,
				MessageID: messageID,
				CreatedAt: now,
			}).Error
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &asset, nil
}

// Bind 建立文件与会话的绑定，对应 Python 版 FileBinding 的写入（file_ref+session_id 唯一）。
func (s *Service) Bind(fileRef, sessionID, messageID string) error {
	if strings.TrimSpace(sessionID) == "" {
		return fmt.Errorf("%w: 缺少会话标识", ErrDenied)
	}
	asset, err := s.Stat(fileRef)
	if err != nil {
		return err
	}
	if asset.State == StateDeleted {
		return fmt.Errorf("%w: 文件已被删除", ErrNotFound)
	}
	gdb, err := db.Get()
	if err != nil {
		return err
	}
	return gdb.Transaction(func(tx *gorm.DB) error {
		var count int64
		if err := tx.Model(&db.FileBinding{}).
			Where("file_ref = ? AND session_id = ?", fileRef, sessionID).
			Count(&count).Error; err != nil {
			return err
		}
		if count > 0 {
			return nil
		}
		return tx.Create(&db.FileBinding{
			FileRef:   fileRef,
			SessionID: sessionID,
			MessageID: messageID,
			CreatedAt: nowF(),
		}).Error
	})
}

// Stat 返回文件资产，对应 Python 版 FileStore.get(admin=True) 的只读视图。
func (s *Service) Stat(fileRef string) (*db.FileAsset, error) {
	if err := validateRef(fileRef); err != nil {
		return nil, err
	}
	gdb, err := db.Get()
	if err != nil {
		return nil, err
	}
	var asset db.FileAsset
	if err := gdb.First(&asset, "file_ref = ?", fileRef).Error; err != nil {
		if db.IsNotFound(err) {
			return nil, fmt.Errorf("%w: %s", ErrNotFound, fileRef)
		}
		return nil, err
	}
	return &asset, nil
}

// Read 读取完整文件并校验大小与 sha256，对应 Python 版 FileStore.read_bytes。
func (s *Service) Read(fileRef string) ([]byte, error) {
	asset, err := s.Stat(fileRef)
	if err != nil {
		return nil, err
	}
	if asset.State != StateReady {
		return nil, fmt.Errorf("%w: 文件内容尚未就绪", ErrNotFound)
	}
	path, err := s.blobPath(fileRef)
	if err != nil {
		return nil, err
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("读取文件失败: %w", err)
	}
	digest := sha256.Sum256(data)
	if int64(len(data)) != asset.Size || hex.EncodeToString(digest[:]) != asset.SHA256 {
		return nil, errors.New("文件内容校验失败")
	}
	s.touch(fileRef)
	return data, nil
}

// Open 打开文件读取器，期间增加 open_readers 计数以阻止清理，
// 对应 Python 版 FileStore.reader。
func (s *Service) Open(fileRef string) (io.ReadCloser, error) {
	if !s.acquireRead() {
		return nil, fmt.Errorf("%w: 文件读取并发已达上限", ErrFileBusy)
	}
	released := false
	defer func() {
		if !released {
			s.releaseRead()
		}
	}()
	asset, err := s.Stat(fileRef)
	if err != nil {
		return nil, err
	}
	if asset.State != StateReady {
		return nil, fmt.Errorf("%w: 文件尚未就绪", ErrNotFound)
	}
	path, err := s.blobPath(fileRef)
	if err != nil {
		return nil, err
	}
	handle, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("打开文件失败: %w", err)
	}
	gdb, err := db.Get()
	if err != nil {
		_ = handle.Close()
		return nil, err
	}
	if err := gdb.Model(&db.FileAsset{}).Where("file_ref = ?", fileRef).
		Updates(map[string]any{
			"open_readers": gorm.Expr("open_readers + 1"),
			"accessed_at":  nowF(),
		}).Error; err != nil {
		_ = handle.Close()
		return nil, fmt.Errorf("更新文件读取状态失败: %w", err)
	}
	released = true
	return &fileReader{svc: s, fileRef: fileRef, handle: handle}, nil
}

// fileReader 是带引用计数的读取器，对应 Python 版 store.reader 的上下文管理器。
type fileReader struct {
	svc     *Service
	fileRef string
	handle  *os.File
	once    sync.Once
}

// Read 读取数据。
func (r *fileReader) Read(p []byte) (int, error) { return r.handle.Read(p) }

// Close 关闭句柄并释放读取器计数（对应 store.reader 的 finally 分支）。
func (r *fileReader) Close() error {
	err := r.handle.Close()
	r.once.Do(func() {
		if gdb, dbErr := db.Get(); dbErr == nil {
			_ = gdb.Model(&db.FileAsset{}).Where("file_ref = ?", r.fileRef).
				Updates(map[string]any{
					"open_readers": gorm.Expr("MAX(open_readers - 1, 0)"),
					"accessed_at":  nowF(),
				}).Error
		}
		r.svc.releaseRead()
	})
	return err
}

// Lease 为文件加租约，租约期内禁止清理，对应 Python 版 FileStore.lease。
func (s *Service) Lease(fileRef string, seconds int) error {
	asset, err := s.Stat(fileRef)
	if err != nil {
		return err
	}
	if asset.State != StateReady {
		return fmt.Errorf("%w: 文件尚未就绪", ErrNotFound)
	}
	gdb, err := db.Get()
	if err != nil {
		return err
	}
	until := nowF() + float64(seconds)
	return gdb.Model(&db.FileAsset{}).Where("file_ref = ?", fileRef).
		Updates(map[string]any{
			"leased_until": gorm.Expr("MAX(leased_until, ?)", until),
			"accessed_at":  nowF(),
		}).Error
}

// Ensure 确保远程文件已落地，驱动 remote → downloading → ready 状态机，
// 对应 Python 版 FileService.ensure：失败时把资产置为 failed 并记录原因。
func (s *Service) Ensure(ctx context.Context, fileRef string) (*db.FileAsset, error) {
	asset, err := s.Stat(fileRef)
	if err != nil {
		return nil, err
	}
	if asset.State == StateReady {
		s.touch(fileRef)
		return asset, nil
	}
	if asset.Origin != OriginRemote {
		return nil, fmt.Errorf("%w: 仅远程来源的文件支持回源下载", ErrDenied)
	}
	if asset.Size > s.maxFileBytes {
		return nil, fmt.Errorf("%w: 文件超过 %d MiB 限制", ErrFileTooLarge, s.cfg.MaxUploadMB)
	}
	if !s.acquireTransfer() {
		return nil, fmt.Errorf("%w: 文件传输并发已达上限", ErrFileBusy)
	}
	defer s.releaseTransfer()

	transferID, err := newTransferToken()
	if err != nil {
		return nil, err
	}
	gdb, err := db.Get()
	if err != nil {
		return nil, err
	}
	// 预留传输凭证：只允许一个传输占用该文件（对应 store._reserve）。
	result := gdb.Model(&db.FileAsset{}).
		Where("file_ref = ? AND transfer_id = ?", fileRef, "").
		Updates(map[string]any{
			"state":            StateDownloading,
			"transfer_id":      transferID,
			"transfer_started": nowF(),
			"reserved_bytes":   s.maxFileBytes,
			"error":            "",
		})
	if result.Error != nil {
		return nil, fmt.Errorf("预留文件传输失败: %w", result.Error)
	}
	if result.RowsAffected == 0 {
		return nil, fmt.Errorf("%w: 文件正在传输", ErrFileBusy)
	}
	updated, err := s.download(ctx, asset, transferID)
	if err != nil {
		s.fail(fileRef, transferID, err.Error())
		return nil, err
	}
	return updated, nil
}

// download 执行回源下载并提交（对应 Python 版 ensure 中的 download_chunks + finish）。
func (s *Service) download(ctx context.Context, asset *db.FileAsset, transferID string) (*db.FileAsset, error) {
	var source map[string]any
	if err := json.Unmarshal([]byte(asset.Source), &source); err != nil {
		return nil, fmt.Errorf("解析文件来源失败: %w", err)
	}
	rawURL, _ := source["url"].(string)
	if strings.TrimSpace(rawURL) == "" {
		return nil, errors.New("文件来源缺少回源地址")
	}
	if err := validateDownloadURL(rawURL, s.TrustedOrigins); err != nil {
		return nil, err
	}
	data, sniffed, err := s.fetch(ctx, rawURL, s.maxFileBytes)
	if err != nil {
		return nil, err
	}
	part, err := s.partPath(asset.FileRef)
	if err != nil {
		return nil, err
	}
	if err := os.WriteFile(part, data, 0o644); err != nil {
		return nil, fmt.Errorf("写入临时文件失败: %w", err)
	}
	blob, err := s.blobPath(asset.FileRef)
	if err != nil {
		_ = os.Remove(part)
		return nil, err
	}
	if err := os.Rename(part, blob); err != nil {
		_ = os.Remove(part)
		return nil, fmt.Errorf("提交文件失败: %w", err)
	}
	digest := sha256.Sum256(data)
	mime := asset.MimeType
	if mime == "" || mime == "application/octet-stream" {
		mime = normalizeMime(sniffed)
	}
	gdb, err := db.Get()
	if err != nil {
		return nil, err
	}
	if err := gdb.Model(&db.FileAsset{}).Where("file_ref = ?", asset.FileRef).
		Updates(map[string]any{
			"size":           int64(len(data)),
			"sha256":         hex.EncodeToString(digest[:]),
			"mime_type":      mime,
			"state":          StateReady,
			"error":          "",
			"reserved_bytes": 0,
			"transfer_id":    "",
			"accessed_at":    nowF(),
		}).Error; err != nil {
		return nil, fmt.Errorf("更新文件资产失败: %w", err)
	}
	return s.Stat(asset.FileRef)
}

// fail 把传输标记为失败并清理半成品，对应 Python 版 FileStore.fail。
func (s *Service) fail(fileRef, transferID, message string) {
	if transferID == "" {
		return
	}
	gdb, err := db.Get()
	if err != nil {
		s.log.Warnf("记录文件传输失败状态时获取数据库失败: %v", err)
		return
	}
	var asset db.FileAsset
	if err := gdb.First(&asset, "file_ref = ?", fileRef).Error; err != nil {
		return
	}
	if asset.TransferID != transferID {
		return
	}
	_ = s.removeBlob(fileRef)
	if part, err := s.partPath(fileRef); err == nil {
		_ = os.Remove(part)
	}
	if err := gdb.Model(&db.FileAsset{}).Where("file_ref = ?", fileRef).
		Updates(map[string]any{
			"state":          StateFailed,
			"error":          truncateRunes(message, 2000),
			"transfer_id":    "",
			"reserved_bytes": 0,
		}).Error; err != nil {
		s.log.Warnf("记录文件传输失败状态失败: %v", err)
	}
}

// touch 刷新文件访问时间，对应 Python 版 FileStore.touch。
func (s *Service) touch(fileRef string) {
	gdb, err := db.Get()
	if err != nil {
		return
	}
	_ = gdb.Model(&db.FileAsset{}).Where("file_ref = ?", fileRef).
		Update("accessed_at", nowF()).Error
}

// removeBlob 删除完整 blob 文件（忽略不存在）。
func (s *Service) removeBlob(fileRef string) error {
	path, err := s.blobPath(fileRef)
	if err != nil {
		return err
	}
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

// acquireRead / releaseRead 限制并发读取数，对应 FileService.acquire_read / release_read。
func (s *Service) acquireRead() bool {
	s.readerMu.Lock()
	defer s.readerMu.Unlock()
	if s.openCount >= maxConcurrentTransfers {
		return false
	}
	s.openCount++
	return true
}

func (s *Service) releaseRead() {
	s.readerMu.Lock()
	defer s.readerMu.Unlock()
	if s.openCount > 0 {
		s.openCount--
	}
}

// acquireTransfer / releaseTransfer 限制并发回源数，对应 max_concurrent_transfers。
func (s *Service) acquireTransfer() bool {
	s.transferMu.Lock()
	defer s.transferMu.Unlock()
	if s.activeTransfers >= maxConcurrentTransfers {
		return false
	}
	s.activeTransfers++
	return true
}

func (s *Service) releaseTransfer() {
	s.transferMu.Lock()
	defer s.transferMu.Unlock()
	if s.activeTransfers > 0 {
		s.activeTransfers--
	}
}

// Cleanup 清理过期缓存与被中断的传输，返回本次回收的文件数量。
// 对应 Python 版 FileStore.cleanup：
//   - startup 时重置读取器/租约计数，清理残留 .part/.blob；
//   - 传输超时或进程重启导致的中断置为 failed；
//   - 远程缓存超过 retention_hours 且无读取者/租约时删除本地副本并回到 remote。
func (s *Service) Cleanup(ctx context.Context, startup bool) (int, error) {
	gdb, err := db.Get()
	if err != nil {
		return 0, err
	}
	now := nowF()
	retention := float64(s.cfg.RetentionHours) * 3600
	var assets []db.FileAsset
	if err := gdb.WithContext(ctx).Where("state <> ?", StateDeleted).Find(&assets).Error; err != nil {
		return 0, fmt.Errorf("读取文件资产失败: %w", err)
	}
	removed := 0
	for index := range assets {
		asset := &assets[index]
		changed := false
		if startup && (asset.OpenReaders != 0 || asset.LeasedUntil != 0) {
			// 进程刚启动，读取者与租约都不可能仍然有效（对应 Python 版 startup 分支）。
			asset.OpenReaders = 0
			asset.LeasedUntil = 0
			changed = true
		}
		if asset.TransferID != "" &&
			(startup || now-asset.TransferStarted > float64(transferTimeout/time.Second)+transferGraceSeconds) {
			if part, err := s.partPath(asset.FileRef); err == nil {
				_ = os.Remove(part)
			}
			_ = s.removeBlob(asset.FileRef)
			asset.TransferID = ""
			asset.ReservedBytes = 0
			asset.State = StateFailed
			asset.Error = "文件传输被中断，请重新发起"
			changed = true
			removed++
			s.log.Warnf("清理被中断的文件传输: %s", asset.FileRef)
		}
		if asset.Origin == OriginRemote && asset.State == StateReady &&
			asset.OpenReaders == 0 && asset.LeasedUntil <= now &&
			now-asset.AccessedAt > retention {
			_ = s.removeBlob(asset.FileRef)
			asset.State = StateRemote
			if err := gdb.WithContext(ctx).Where("file_ref = ?", asset.FileRef).Delete(&db.FileParse{}).Error; err != nil {
				s.log.Warnf("清理文件解析记录失败: %v", err)
			}
			removed++
			changed = true
		}
		if changed {
			if err := gdb.WithContext(ctx).Model(&db.FileAsset{}).Where("file_ref = ?", asset.FileRef).
				Updates(map[string]any{
					"state":          asset.State,
					"error":          asset.Error,
					"open_readers":   asset.OpenReaders,
					"leased_until":   asset.LeasedUntil,
					"transfer_id":    asset.TransferID,
					"reserved_bytes": asset.ReservedBytes,
				}).Error; err != nil {
				return removed, fmt.Errorf("更新文件资产失败: %w", err)
			}
		}
	}
	if startup {
		s.cleanupOrphans(ctx)
	}
	return removed, nil
}

// cleanupOrphans 清理存储目录中无主或状态不一致的 .part/.blob，
// 对应 Python 版 cleanup 的 startup 目录扫描分支。
func (s *Service) cleanupOrphans(ctx context.Context) {
	gdb, err := db.Get()
	if err != nil {
		return
	}
	var assets []db.FileAsset
	if err := gdb.WithContext(ctx).Find(&assets).Error; err != nil {
		return
	}
	indexed := make(map[string]db.FileAsset, len(assets))
	for _, asset := range assets {
		indexed[asset.FileRef] = asset
	}
	entries, err := os.ReadDir(s.root)
	if err != nil {
		return
	}
	for _, entry := range entries {
		name := entry.Name()
		partial := strings.HasSuffix(name, ".part")
		if !partial && !strings.HasSuffix(name, ".blob") {
			continue
		}
		stem := strings.TrimSuffix(strings.TrimSuffix(name, ".part"), ".blob")
		if !refPattern.MatchString(stem) {
			continue
		}
		if partial {
			_ = os.Remove(filepath.Join(s.root, name))
			continue
		}
		asset, ok := indexed[stem]
		if !ok || asset.State != StateReady {
			_ = os.Remove(filepath.Join(s.root, name))
		}
	}
}

// Start 启动文件服务：先做一次启动清理，再按 60 秒周期清理过期缓存。
// 对应 Python 版 get_file_service() 初始化 + periodic_file_cleanup 循环。
func (s *Service) Start(ctx context.Context) {
	s.managerMu.Lock()
	if s.manager != nil {
		s.managerMu.Unlock()
		return
	}
	s.managerMu.Unlock()
	if _, err := s.Cleanup(ctx, true); err != nil {
		s.log.Errorf("文件服务启动清理失败: %v", err)
	}
	manager := async.NewManager()
	manager.Add(ctx, async.FuncTask{
		TaskName: "files.cleanup",
		Every:    cleanupInterval,
		Fn: func(runCtx context.Context) error {
			removed, err := s.Cleanup(runCtx, false)
			if err == nil && removed > 0 {
				s.log.Infof("文件缓存清理完成：回收 %d 个文件", removed)
			}
			return err
		},
	})
	s.managerMu.Lock()
	s.manager = manager
	s.managerMu.Unlock()
	s.log.Infof("文件服务已启动: %s", s.root)
}

// Stop 停止周期清理任务。
func (s *Service) Stop(ctx context.Context) {
	s.managerMu.Lock()
	manager := s.manager
	s.manager = nil
	s.managerMu.Unlock()
	if manager != nil {
		manager.StopAll()
	}
}

// nowF 返回与 Python 版 time.time() 对齐的浮点秒时间戳。
func nowF() float64 {
	return float64(time.Now().UnixNano()) / 1e9
}
