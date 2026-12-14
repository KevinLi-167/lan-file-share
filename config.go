package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync"
)

// 前台列表的轮询间隔。上下限是刻意定的：
//   - 小于 5 秒，老安卓上几乎等于持续占用带宽，插着充电也费电；
//   - 大于 300 秒，切回前台时列表基本是「过期」的，不如手动刷新。
const (
	defaultRefreshSeconds = 20
	minRefreshSeconds     = 5
	maxRefreshSeconds     = 300
)

// Config 是可调设置，和共享列表分开存：用户可能想换一个 items.json 重来，
// 但不想因此丢掉「刷新间隔」这种环境偏好。
type Config struct {
	// RefreshSeconds 是前台的自动刷新间隔（秒），默认 20。
	RefreshSeconds int `json:"refreshSeconds"`
}

// Settings 是 Config 的磁盘持久化包装，读写由一把锁保护。
type Settings struct {
	mu   sync.Mutex
	path string
	data Config
}

func NewSettings(path string) *Settings {
	return &Settings{
		path: path,
		data: Config{RefreshSeconds: defaultRefreshSeconds},
	}
}

func (s *Settings) Load() error {
	s.mu.Lock()
	defer s.mu.Unlock()

	data, err := os.ReadFile(s.path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil // 第一次运行没有配置文件，用默认值
		}
		return err
	}
	if len(data) == 0 {
		return nil
	}

	var cfg Config
	if err := json.Unmarshal(data, &cfg); err != nil {
		// 配置文件坏了不值得让程序起不来，也不值得留档：它只有一个字段，
		// 退回默认值比让用户对着报错发愣更有用。
		s.data = Config{RefreshSeconds: defaultRefreshSeconds}
		return fmt.Errorf("配置文件无法解析，已改用默认值: %w", err)
	}

	if cfg.RefreshSeconds == 0 {
		cfg.RefreshSeconds = defaultRefreshSeconds
	}
	cfg.RefreshSeconds = clampRefresh(cfg.RefreshSeconds)
	s.data = cfg
	return nil
}

func (s *Settings) Get() Config {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.data
}

// SetRefreshSeconds 校验并保存刷新间隔，返回生效后的配置。
func (s *Settings) SetRefreshSeconds(sec int) (Config, error) {
	if sec < minRefreshSeconds || sec > maxRefreshSeconds {
		return s.Get(), fmt.Errorf("刷新间隔需要在 %d~%d 秒之间", minRefreshSeconds, maxRefreshSeconds)
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	s.data.RefreshSeconds = sec
	if err := s.saveLocked(); err != nil {
		return s.data, err
	}
	return s.data, nil
}

// saveLocked 必须在持有锁的情况下调用。
func (s *Settings) saveLocked() error {
	if err := os.MkdirAll(filepath.Dir(s.path), 0o755); err != nil {
		return err
	}
	data, err := json.MarshalIndent(s.data, "", "  ")
	if err != nil {
		return err
	}
	tmp := s.path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return err
	}
	if err := os.Rename(tmp, s.path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

func clampRefresh(sec int) int {
	if sec < minRefreshSeconds {
		return minRefreshSeconds
	}
	if sec > maxRefreshSeconds {
		return maxRefreshSeconds
	}
	return sec
}
