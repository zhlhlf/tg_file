// userbots - 下载

package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"

	"github.com/amarnathcjd/gogram/telegram"
)

type downloadResult struct {
	FinalPath string
	Handled   bool
}

var errFileReferenceExpired = errors.New("文件引用已失效")

func markFileReferenceExpired(err error) error {
	if err == nil {
		return errFileReferenceExpired
	}
	return fmt.Errorf("%w: %v", errFileReferenceExpired, err)
}

func isFileReferenceExpiredError(err error) bool {
	return errors.Is(err, errFileReferenceExpired) || telegram.MatchError(err, "FILE_REFERENCE")
}

func (infos *Infos) getLatestMessageID(client *telegram.Client, cid int64) (int32, error) {
	ms, err := client.GetMessages(cid, &telegram.SearchOption{Limit: 1})
	if err != nil {
		return 0, err
	}
	if len(ms) == 0 {
		return 0, nil
	}
	return ms[0].ID, nil
}

func formatProgressMB(bytes int64) string {
	if bytes < 0 {
		bytes = 0
	}
	return fmt.Sprintf("%.2fM", float64(bytes)/(1024*1024))
}

func (infos *Infos) downloadMessage(ctx context.Context, sourceClient *telegram.Client, downloadClient *telegram.Client, outputRoot string, sourceMsg telegram.NewMessage, downloadMsg telegram.NewMessage, accountName string, relayCounter *uint64, cache *mediaResolveCache, task DownloadChannel) (*downloadResult, error) {
	if len(infos.RelayBotClients) > 0 && relayCounter != nil {
		return infos.downloadMessageViaRelay(ctx, sourceClient, outputRoot, sourceMsg, accountName, relayCounter, cache, task)
	}
	return infos.downloadMessageToFile(ctx, sourceClient, downloadClient, outputRoot, sourceMsg, downloadMsg, accountName, cache, task)
}

func (infos *Infos) downloadMessageToFile(ctx context.Context, sourceClient *telegram.Client, downloadClient *telegram.Client, outputRoot string, sourceMsg telegram.NewMessage, downloadMsg telegram.NewMessage, accountName string, cache *mediaResolveCache, task DownloadChannel) (*downloadResult, error) {
	targetInfo, err := infos.resolveMediaTarget(ctx, sourceClient, outputRoot, sourceMsg, cache, task)
	if err != nil {
		return nil, err
	}
	if infos.shouldSkipByFileName(targetInfo.FileName, targetInfo.FinalPath, task) {
		return &downloadResult{FinalPath: targetInfo.FinalPath, Handled: true}, nil
	}
	displayLocalPath := func(path string) string {
		cleanPath := filepath.Clean(path)
		cleanRoot := filepath.Clean(outputRoot)
		if relPath, relErr := filepath.Rel(cleanRoot, cleanPath); relErr == nil && relPath != "." && !strings.HasPrefix(relPath, "..") {
			return relPath
		}
		rootWithSep := cleanRoot + string(os.PathSeparator)
		if strings.HasPrefix(cleanPath, rootWithSep) {
			return strings.TrimPrefix(cleanPath, rootWithSep)
		}
		return filepath.Base(cleanPath)
	}

	if infos != nil && infos.Conf != nil && infos.Conf.Download.Rclone.Enabled {
		if remotePath, remoteErr := infos.rcloneRemotePath(outputRoot, targetInfo.FinalPath); remoteErr == nil {
			debugf("检查远端文件是否存在: path: %s remote: %s", displayLocalPath(targetInfo.FinalPath), remotePath)
		} else {
			debugf("检查文件是否存在: path: %s", displayLocalPath(targetInfo.FinalPath))
		}
	}
	if handled, err := infos.ensureExistingMediaTarget(ctx, outputRoot, targetInfo.FinalPath); err != nil {
		return nil, err
	} else if handled {
		return &downloadResult{FinalPath: targetInfo.FinalPath, Handled: true}, nil
	}

	tmpDir := filepath.Join(infos.FilesPath, "tmp")
	if err := os.MkdirAll(tmpDir, 0755); err != nil {
		return nil, err
	}

	tmpFileName := fmt.Sprintf("%d_%d%s.tmp", sourceMsg.ChatID(), sourceMsg.ID, targetInfo.Ext)
	if targetInfo.HasContent && targetInfo.Content != "" {
		tmpFileName = fmt.Sprintf("%d_%d - %s%s.tmp", sourceMsg.ChatID(), sourceMsg.ID, targetInfo.Content, targetInfo.Ext)
	}
	tmpPath := filepath.Join(tmpDir, tmpFileName)
	log.Printf("下载文件: user: %s final: %s", accountName, displayLocalPath(targetInfo.FinalPath))
	success := false
	defer func() {
		if !success {
			_ = os.Remove(tmpPath)
		}
	}()

	fileCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	stallTimeout := infos.Conf.DownloadStallTimeout()
	stallSeconds := int(stallTimeout / time.Second)

	workers := infos.Conf.Download.FileWorkers
	if workers <= 0 {
		workers = infos.Conf.Workers
	}
	if workers <= 0 {
		workers = 1
	}
	if downloadMsg.File == nil || downloadMsg.Media() == nil {
		refreshed, refreshErr := infos.refreshMessageMedia(downloadClient, downloadMsg, accountName, func() error {
			return infos.ensureUserBotAlive(ctx, downloadClient, accountName)
		})
		if refreshErr != nil {
			return nil, fmt.Errorf("下载消息缺少文件信息: sourceCid=%d sourceMid=%d downloadCid=%d downloadMid=%d: %w", sourceMsg.ChatID(), sourceMsg.ID, downloadMsg.ChatID(), downloadMsg.ID, refreshErr)
		}
		downloadMsg = refreshed
	}
	sourceCid, sourceMid := sourceMsg.ChatID(), sourceMsg.ID
	downloadCid, downloadMid := downloadMsg.ChatID(), downloadMsg.ID
	botCaption := strings.TrimSpace(extractMessageContent(downloadMsg))
	botLabel := strings.TrimSpace(accountName)
	if parts := strings.Split(botLabel, "->"); len(parts) > 1 {
		candidate := strings.TrimSpace(parts[len(parts)-1])
		if candidate != "" {
			botLabel = candidate
		}
	}
	lastProgressAt := time.Time{}
	var lastSizeChangeUnix atomic.Int64
	lastSizeChangeUnix.Store(time.Now().UnixNano())
	var lastObservedSize atomic.Int64
	lastObservedSize.Store(-1)
	var noSizeChangeAbort atomic.Bool
	progressCallback := func(info *telegram.ProgressInfo) {
		if info == nil {
			return
		}
		speedText := strings.TrimSpace(info.SpeedString())
		if infos == nil || infos.Conf == nil || !infos.Conf.Debug {
			return
		}
		now := time.Now()
		if !lastProgressAt.IsZero() && now.Sub(lastProgressAt) < time.Second {
			return
		}
		lastProgressAt = now
		downloadedText := formatProgressMB(info.Current)
		totalText := formatProgressMB(info.TotalSize)
		debugf("下载进度: bot: %s cap: %q progress: %.2f%% x/all: %s/%s speed: %s eta: %s", botLabel, botCaption, info.Percentage, downloadedText, totalText, speedText, info.ETAString())
	}
	watchdogDone := make(chan struct{})
	go func() {
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-watchdogDone:
				return
			case <-fileCtx.Done():
				return
			case <-ticker.C:
				currentSize := int64(-1)
				if fi, statErr := os.Stat(tmpPath); statErr == nil {
					currentSize = fi.Size()
				}
				if currentSize != lastObservedSize.Load() {
					lastObservedSize.Store(currentSize)
					lastSizeChangeUnix.Store(time.Now().UnixNano())
				}
				lastAt := time.Unix(0, lastSizeChangeUnix.Load())
				if time.Since(lastAt) < stallTimeout {
					continue
				}
				if noSizeChangeAbort.CompareAndSwap(false, true) {
					warnf("下载停滞，%d秒内文件大小无变化，取消本次下载: bot: %s cap: %q size: %d sourceCid: %d sourceMid: %d downloadCid: %d downloadMid: %d", stallSeconds, botLabel, botCaption, currentSize, sourceCid, sourceMid, downloadCid, downloadMid)
					cancel()
				}
				return
			}
		}
	}()
	downloadOpts := &telegram.DownloadOptions{
		FileName:         tmpPath,
		Threads:          workers,
		Ctx:              fileCtx,
		ProgressCallback: progressCallback,
		ProgressInterval: 1,
	}
	_, err = downloadClient.DownloadMedia(downloadMsg.Media(), downloadOpts)
	if err != nil && telegram.MatchError(err, "FILE_REFERENCE") {
		return nil, markFileReferenceExpired(fmt.Errorf("下载媒体时文件引用失效: sourceCid=%d sourceMid=%d downloadCid=%d downloadMid=%d bot=%s: %w", sourceCid, sourceMid, downloadCid, downloadMid, botLabel, err))
	}

	close(watchdogDone)
	if err != nil {
		if noSizeChangeAbort.Load() {
			return nil, fmt.Errorf("下载停滞: %d秒内文件大小无变化，交由上层重试: sourceCid=%d sourceMid=%d downloadCid=%d downloadMid=%d", stallSeconds, sourceCid, sourceMid, downloadCid, downloadMid)
		}
		return nil, fmt.Errorf("下载失败: sourceCid=%d sourceMid=%d downloadCid=%d downloadMid=%d: %w", sourceCid, sourceMid, downloadCid, downloadMid, err)
	}

	dir := filepath.Dir(targetInfo.FinalPath)
	fi, statErr := os.Stat(tmpPath)
	if statErr != nil {
		return nil, statErr
	}
	if downloadMsg.File != nil && downloadMsg.File.Size > 0 {
		if fi.Size() != downloadMsg.File.Size {
			return nil, fmt.Errorf("文件大小校验失败: 期望 %d, 实际 %d", downloadMsg.File.Size, fi.Size())
		}
	}

	// 这里只做大小校验，避免误判导致有效文件被删除。

	if err := os.MkdirAll(dir, 0755); err != nil {
		return nil, err
	}
	if err := os.Rename(tmpPath, targetInfo.FinalPath); err != nil {
		if os.IsExist(err) {
			_ = os.Remove(targetInfo.FinalPath)
			if err := os.Rename(tmpPath, targetInfo.FinalPath); err != nil {
				return nil, err
			}
		} else {
			return nil, err
		}
	}

	log.Printf("下载完成: %s", displayLocalPath(targetInfo.FinalPath))
	success = true
	return &downloadResult{FinalPath: targetInfo.FinalPath, Handled: false}, nil
}
