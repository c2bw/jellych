package stream

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

// Twitch VOD IDs are numeric. Cleanup is limited to them so other recordings a
// user keeps in the same folder are never treated as expired downloads.
var twitchVODIDRE = regexp.MustCompile(`^[0-9]{1,64}$`)

// RecoverInterruptedDownloads restores conversion backups and removes abandoned
// partials before metadata synchronization can prune recordings.
func (d *VODDownloader) RecoverInterruptedDownloads() error {
	d.Lock()
	dir := d.dir
	d.Unlock()
	if dir == "" {
		return nil
	}
	return d.cleanupInterruptedPartials(dir)
}

// StartCleanup removes expired downloads immediately and once per hour.
func (d *VODDownloader) StartCleanup(ctx context.Context) {
	d.runCleanup(time.Now())

	go func() {
		ticker := time.NewTicker(vodDownloadCleanupInterval)
		defer ticker.Stop()
		for {
			select {
			case now := <-ticker.C:
				d.runCleanup(now)
			case <-ctx.Done():
				return
			}
		}
	}()
}

func (d *VODDownloader) runCleanup(now time.Time) {
	deleted, err := d.cleanupExpired(now)
	if err != nil {
		slog.Error("failed to clean up expired vod downloads", "error", err)
	}
	if deleted > 0 {
		slog.Info("cleaned up expired vod downloads", "deleted", deleted)
	}
}

func (d *VODDownloader) cleanupExpired(now time.Time) (int, error) {
	d.Lock()
	dir := d.dir
	retention := d.retention
	d.Unlock()

	if dir == "" {
		return 0, nil
	}

	dirInfo, err := os.Stat(dir)
	if errors.Is(err, os.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("failed to inspect vod downloads folder: %w", err)
	}
	if !dirInfo.IsDir() {
		return 0, fmt.Errorf("vod downloads path is not a directory: %s", dir)
	}

	partialErr := d.cleanupInterruptedPartials(dir)

	entries, err := os.ReadDir(dir)
	if err != nil {
		return 0, errors.Join(partialErr, fmt.Errorf("failed to read vod downloads folder: %w", err))
	}

	cutoff := now.Add(-retention)
	deleted := 0
	var cleanupErrs []error
	if partialErr != nil {
		cleanupErrs = append(cleanupErrs, partialErr)
	}
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		if filepath.Ext(name) != ".mkv" {
			continue
		}
		id := strings.TrimSuffix(name, ".mkv")
		if !twitchVODIDRE.MatchString(id) {
			continue
		}

		info, err := entry.Info()
		if err != nil {
			cleanupErrs = append(cleanupErrs, fmt.Errorf("failed to inspect %q: %w", name, err))
			continue
		}
		if !info.Mode().IsRegular() {
			continue
		}
		if info.Size() > 0 && !info.ModTime().Before(cutoff) {
			continue
		}

		path := filepath.Join(dir, name)
		removed, err := d.removeExpired(dir, id, path, cutoff)
		if err != nil {
			cleanupErrs = append(cleanupErrs, fmt.Errorf("failed to delete %q: %w", name, err))
			continue
		}
		if !removed {
			continue
		}
		deleted++
		slog.Info("expired vod download deleted", "id", id, "output", path, "age", now.Sub(info.ModTime()))
	}
	return deleted, errors.Join(cleanupErrs...)
}

func (d *VODDownloader) cleanupInterruptedPartials(dir string) error {
	partialDir := vodPartialDir(dir)
	entries, err := os.ReadDir(partialDir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("failed to read interrupted vod downloads: %w", err)
	}

	var cleanupErrs []error
	for _, entry := range entries {
		if entry.IsDir() || filepath.Ext(entry.Name()) != ".original" {
			continue
		}
		id := strings.TrimSuffix(entry.Name(), ".original")
		if !vodDownloadIDRE.MatchString(id) {
			continue
		}
		if err := d.recoverInterruptedConversion(dir, id); err != nil {
			cleanupErrs = append(cleanupErrs, fmt.Errorf("failed to recover interrupted conversion %q: %w", entry.Name(), err))
		}
	}
	for _, entry := range entries {
		if entry.IsDir() || filepath.Ext(entry.Name()) != ".part" {
			continue
		}
		path := filepath.Join(partialDir, entry.Name())
		removed, err := d.removeInterruptedPartial(dir, path)
		if err != nil {
			cleanupErrs = append(cleanupErrs, fmt.Errorf("failed to delete interrupted download %q: %w", entry.Name(), err))
			continue
		}
		if removed {
			slog.Info("interrupted vod download deleted", "output", path)
		}
	}
	return errors.Join(cleanupErrs...)
}

func (d *VODDownloader) recoverInterruptedConversion(dir, id string) error {
	d.Lock()
	defer d.Unlock()
	if d.dir != dir {
		return nil
	}
	if _, removing := d.removing[id]; removing {
		return nil
	}
	if d.active != nil {
		if _, ok := d.active[id]; ok {
			return nil
		}
	}
	backupPath := vodConversionBackupPath(dir, id)
	outputPath := vodDownloadPath(dir, id)
	if info, err := os.Stat(outputPath); err == nil && info.Mode().IsRegular() && info.Size() > 0 {
		if err := syncVODConversionDirectory(outputPath); err != nil {
			return fmt.Errorf("failed to sync installed vod before removing conversion backup: %w", err)
		}
		if err := os.Remove(backupPath); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		slog.Info("removed completed vod conversion backup", "id", id, "backup", backupPath)
		return nil
	} else if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := os.Rename(backupPath, outputPath); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	slog.Warn("restored original vod after interrupted conversion", "id", id, "output", outputPath)
	return nil
}

func (d *VODDownloader) removeInterruptedPartial(dir, path string) (bool, error) {
	d.Lock()
	defer d.Unlock()
	if d.dir != dir {
		return false, nil
	}
	for _, download := range d.active {
		if download != nil && download.tempPath == path {
			return false, nil
		}
	}
	if err := os.Remove(path); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

func (d *VODDownloader) removeExpired(dir, id, path string, cutoff time.Time) (bool, error) {
	d.Lock()
	defer d.Unlock()

	if d.dir != dir {
		return false, nil
	}
	if d.active != nil {
		if _, ok := d.active[id]; ok {
			return false, nil
		}
	}
	// A download or conversion may have replaced the candidate since the
	// directory scan. Check the current file while holding the lifecycle lock.
	info, err := os.Stat(path)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !info.Mode().IsRegular() || (info.Size() > 0 && !info.ModTime().Before(cutoff)) {
		return false, nil
	}
	if err := os.Remove(vodConversionBackupPath(dir, id)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return false, err
	}
	if err := os.Remove(path); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}
