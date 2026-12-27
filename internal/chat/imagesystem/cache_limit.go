package imagesystem

// 图片缓存的条目上限与淘汰。
//
// 背景：图片缓存由两部分组成 —— 数据库里的 images 记录（哈希、描述、
// 最近使用时间）与 data/images 下的缓存文件。描述本身很小，**文件才是
// 磁盘占用的大头**。以前只有「按天清理」（image_cache_cleanup.go，按
// 保留天数删文件），没有**条目数上限**：一个只跑几天的机器人缓存了十万
// 张图也照样占着磁盘，直到清理任务碰巧跑到。
//
// 这里补上条目数上限：超出时按**最旧优先**淘汰（不是随便挑一条），
// 保证最近还在用的图片留在缓存里。

import (
	"context"
	"os"
	"sort"
	"time"

	"github.com/maibot/maibot/internal/common/logger"
	"github.com/maibot/maibot/internal/db"
)

// MaxCachedImages 是图片缓存的条目上限。
//
// 默认 5000 条：按每张图几百 KB 估算，约为几 GB 磁盘占用；
// 超过上限时按最旧优先淘汰（见 EnforceImageCacheLimit）。
const MaxCachedImages = 5000

// EnforceImageCacheLimit 强制图片缓存不超过 maxImages 条。
//
// 淘汰顺序：**最旧优先**。「最旧」按引用时间判定
// （最近使用时间 last_used_time，没有则用登记时间 record_time），
// 引用时间相同再按记录 ID 升序 —— 结果确定、可复现，不会「随机」淘汰。
//
// maxImages <= 0 时使用 MaxCachedImages。
//
// 淘汰会同时删除缓存文件与数据库记录（文件才是占磁盘的大头）。
// 返回被淘汰的条目数。
func EnforceImageCacheLimit(ctx context.Context, maxImages int) (int, error) {
	if maxImages <= 0 {
		maxImages = MaxCachedImages
	}
	log := logger.Get("image")
	gdb, err := db.Get()
	if err != nil {
		return 0, err
	}
	var records []db.Image
	if err := gdb.WithContext(ctx).
		Where("image_type = ?", db.ImageImage).
		Find(&records).Error; err != nil {
		return 0, err
	}
	excess := len(records) - maxImages
	if excess <= 0 {
		return 0, nil
	}

	// 按引用时间升序（同时间按 ID 升序）：最旧的排在最前面。
	sort.SliceStable(records, func(i, j int) bool {
		ti := imageReferenceTime(records[i])
		tj := imageReferenceTime(records[j])
		if !ti.Equal(tj) {
			return ti.Before(tj)
		}
		return records[i].ID < records[j].ID
	})

	removed := 0
	for _, victim := range records[:excess] {
		if victim.FullPath != "" && fileExists(victim.FullPath) {
			if err := os.Remove(victim.FullPath); err != nil {
				log.Warnf("淘汰图片缓存文件失败: %s, error=%v", victim.FullPath, err)
			}
		}
		if err := gdb.WithContext(ctx).Delete(&db.Image{}, victim.ID).Error; err != nil {
			log.Warnf("淘汰图片缓存记录失败: #%d, error=%v", victim.ID, err)
			continue
		}
		removed++
	}
	if removed > 0 {
		log.Infof("图片缓存超出上限 %d 条，按最旧优先淘汰 %d 条", maxImages, removed)
	}
	return removed, nil
}

// imageReferenceTime 返回一条图片记录的引用时间。
//
// 优先用最近使用时间（最近还在用的图片不该被淘汰），
// 没有则退回登记时间。
func imageReferenceTime(record db.Image) time.Time {
	if record.LastUsedTime != nil && !record.LastUsedTime.IsZero() {
		return *record.LastUsedTime
	}
	return record.RecordTime
}
