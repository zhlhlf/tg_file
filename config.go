package main

import (
	"fmt"
	"log" // 用于日志记录
	"os"  // 用于文件操作
	"strconv"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// Conf 结构体定义了程序运行所需的各项配置参数
// 通过 yaml 标签与配置文件进行映射
const (
	loginModeQR    = "qr"
	loginModePhone = "phone"
)

type Conf struct {
	AppHash   string    `yaml:"hash"`                // Telegram API Hash, 从 my.telegram.org 获取
	BotTokens []string  `yaml:"botTokens"`           // Telegram Bot Token 列表, 用于交互和管理
	Proxy     string    `yaml:"proxy,omitempty"`     // 代理服务器地址, 用于连接 Telegram
	Debug     bool      `yaml:"debug,omitempty"`     // 是否启用调试日志
	DC        int       `yaml:"dc,omitempty"`        // 指定连接的 Telegram 数据中心 (Data Center) ID
	Workers   int       `yaml:"workers,omitempty"`   // 文件下载/串流时的并发协程数
	AppID     int32     `yaml:"id"`                  // Telegram API ID, 从 my.telegram.org 获取
	AdminIDs  []int64   `yaml:"adminIDs,omitempty"`  // 管理员 ID 列表, 拥有管理权限
	WhiteIDs  []int64   `yaml:"whiteIDs,omitempty"`  // 白名单 ID 列表, 允许使用部分功能
	LoginMode string    `yaml:"loginMode,omitempty"` // 登录方式: qr|phone, 默认 qr
	UserBots  []UserBot `yaml:"userBots,omitempty"`  // 多 UserBot 账号配置
	Download  Download  `yaml:"download,omitempty"`  // 自动下载任务配置
}

type UserBot struct {
	Name      string `yaml:"-"`
	Phone     string `yaml:"phone,omitempty"`
	Password  string `yaml:"password,omitempty"`
	UserID    int64  `yaml:"userID,omitempty"`
	DC        int    `yaml:"dc,omitempty"`
	LoginMode string `yaml:"loginMode,omitempty"` // 覆盖全局登录方式: qr|phone
}

type Download struct {
	Enabled             bool              `yaml:"enabled"`
	OutputDir           string            `yaml:"outputDir,omitempty"`
	MaxCaptionLength    int               `yaml:"max_caption_length,omitempty"` // 文件名中 caption 的最大长度，默认 90；小于等于 0 时也使用 90
	GlobalTypes         []string          `yaml:"globalTypes,omitempty"`
	SkipNameContains    []string          `yaml:"skipNameContains,omitempty"`    // 最终文件名包含任一字符串时跳过下载
	RequireNameContains []string          `yaml:"requireNameContains,omitempty"` // 最终文件名必须包含任一字符串才下载
	MinSize             int64             `yaml:"minSize,omitempty"`             // 全局文件大小下限, 0 表示不限制
	MaxSize             int64             `yaml:"maxSize,omitempty"`             // 全局文件大小上限, 0 表示不限制
	Channels            []DownloadChannel `yaml:"channels,omitempty"`
	Concurrent          int               `yaml:"concurrent,omitempty"`   // 同时并发下载的频道数量限制, 0 表示不限制
	FileWorkers         int               `yaml:"fileWorkers,omitempty"`  // 每个文件内部的并发分片数, 0 表示使用全局 workers
	BatchSize           int               `yaml:"batchSize,omitempty"`    // 每次批量获取消息的大小，默认 100
	BatchDelay          int               `yaml:"batchDelay,omitempty"`   // 下载队列生产者循环等待时间(秒), 默认 4
	Timeout             int               `yaml:"timeout,omitempty"`      // 下载无进度超时(秒), 默认 60
	FetchMode           string            `yaml:"fetchMode,omitempty"`    // 消息发现方式: auto|search|history|ids，默认 auto
	ScanInterval        int               `yaml:"scanInterval,omitempty"` // 定时扫描间隔(秒), 0 表示不配置（代码默认 300s）
	ForceJoin           bool              `yaml:"forceJoin,omitempty"`    // 当账号未加入频道时尝试自动加入 (全局开关)
	Rclone              Rclone            `yaml:"rclone,omitempty"`       // rclone 远端存在性检查配置
}

type downloadRaw struct {
	Enabled             bool              `yaml:"enabled"`
	OutputDir           string            `yaml:"outputDir,omitempty"`
	MaxCaptionLength    int               `yaml:"max_caption_length,omitempty"`
	GlobalTypes         []string          `yaml:"globalTypes,omitempty"`
	SkipNameContains    []string          `yaml:"skipNameContains,omitempty"`
	RequireNameContains []string          `yaml:"requireNameContains,omitempty"`
	MinSize             any               `yaml:"minSize,omitempty"`
	MaxSize             any               `yaml:"maxSize,omitempty"`
	Channels            []DownloadChannel `yaml:"channels,omitempty"`
	Concurrent          int               `yaml:"concurrent,omitempty"`
	FileWorkers         int               `yaml:"fileWorkers,omitempty"`
	BatchSize           int               `yaml:"batchSize,omitempty"`
	BatchDelay          int               `yaml:"batchDelay,omitempty"`
	Timeout             int               `yaml:"timeout,omitempty"`
	FetchMode           string            `yaml:"fetchMode,omitempty"`
	ScanInterval        int               `yaml:"scanInterval,omitempty"`
	ForceJoin           bool              `yaml:"forceJoin,omitempty"`
	Rclone              Rclone            `yaml:"rclone,omitempty"`
}

func (conf *Download) UnmarshalYAML(value *yaml.Node) error {
	var raw downloadRaw
	if err := value.Decode(&raw); err != nil {
		return err
	}
	minSize, err := parseSizeField(raw.MinSize, "download.minSize")
	if err != nil {
		return err
	}
	maxSize, err := parseSizeField(raw.MaxSize, "download.maxSize")
	if err != nil {
		return err
	}
	if minSize > 0 && maxSize > 0 && minSize > maxSize {
		return fmt.Errorf("download.minSize 不能大于 download.maxSize")
	}
	for idx, ch := range raw.Channels {
		effectiveMin := minSize
		if ch.MinSize > 0 {
			effectiveMin = ch.MinSize
		}
		effectiveMax := maxSize
		if ch.MaxSize > 0 {
			effectiveMax = ch.MaxSize
		}
		if effectiveMin > 0 && effectiveMax > 0 && effectiveMin > effectiveMax {
			return fmt.Errorf("download.channels[%d] 最小文件大小不能大于最大文件大小", idx)
		}
	}
	*conf = Download{
		Enabled:             raw.Enabled,
		OutputDir:           raw.OutputDir,
		MaxCaptionLength:    raw.MaxCaptionLength,
		GlobalTypes:         raw.GlobalTypes,
		SkipNameContains:    raw.SkipNameContains,
		RequireNameContains: raw.RequireNameContains,
		MinSize:             minSize,
		MaxSize:             maxSize,
		Channels:            raw.Channels,
		Concurrent:          raw.Concurrent,
		FileWorkers:         raw.FileWorkers,
		BatchSize:           raw.BatchSize,
		BatchDelay:          raw.BatchDelay,
		Timeout:             raw.Timeout,
		FetchMode:           strings.TrimSpace(raw.FetchMode),
		ScanInterval:        raw.ScanInterval,
		ForceJoin:           raw.ForceJoin,
		Rclone:              raw.Rclone,
	}
	return nil
}

const defaultDownloadTimeout = 60 * time.Second

// DownloadStallTimeout 返回下载过程中文件大小长时间没有变化时的超时时间。
func (conf *Conf) DownloadStallTimeout() time.Duration {
	if conf == nil || conf.Download.Timeout <= 0 {
		return defaultDownloadTimeout
	}
	return time.Duration(conf.Download.Timeout) * time.Second
}

type Rclone struct {
	Enabled      bool     `yaml:"enabled"`
	ConfigFile   string   `yaml:"configFile,omitempty"`
	Remote       string   `yaml:"remote,omitempty"`
	CheckRemote  []string `yaml:"checkRemote,omitempty"`  // 远端存在性检查根路径列表；为空时使用 remote
	TransferMode string   `yaml:"transferMode,omitempty"` // move 或 copy, 默认 move
	FuzzyMatchID bool     `yaml:"fuzzyMatchID,omitempty"` // 远端存在性检查时只按消息 ID 匹配，适合文件名规则变更后重扫
}

type rcloneRaw struct {
	Enabled      bool      `yaml:"enabled"`
	ConfigFile   string    `yaml:"configFile,omitempty"`
	Remote       string    `yaml:"remote,omitempty"`
	CheckRemote  yaml.Node `yaml:"checkRemote,omitempty"`
	TransferMode string    `yaml:"transferMode,omitempty"`
	FuzzyMatchID bool      `yaml:"fuzzyMatchID,omitempty"`
}

func (conf *Rclone) UnmarshalYAML(value *yaml.Node) error {
	var raw rcloneRaw
	if err := value.Decode(&raw); err != nil {
		return err
	}
	checkRemote, err := parseStringListNode(raw.CheckRemote, "checkRemote")
	if err != nil {
		return err
	}
	*conf = Rclone{
		Enabled:      raw.Enabled,
		ConfigFile:   raw.ConfigFile,
		Remote:       raw.Remote,
		CheckRemote:  checkRemote,
		TransferMode: raw.TransferMode,
		FuzzyMatchID: raw.FuzzyMatchID,
	}
	return nil
}

type DownloadChannel struct {
	ID                  int64    `yaml:"id"`
	FromMessageID       int32    `yaml:"fromMessageID"`
	User                string   `yaml:"user,omitempty"`
	Join                string   `yaml:"join,omitempty"`
	Dir                 string   `yaml:"dir,omitempty"`
	Types               []string `yaml:"types,omitempty"`
	RequireNameContains []string `yaml:"requireNameContains,omitempty"`
	MinSize             int64    `yaml:"minSize,omitempty"`
	MaxSize             int64    `yaml:"maxSize,omitempty"`
	ForceJoin           bool     `yaml:"forceJoin,omitempty"`
}

type confRaw struct {
	AppHash   string       `yaml:"hash"`
	BotTokens any          `yaml:"botTokens"`
	Proxy     string       `yaml:"proxy,omitempty"`
	Debug     bool         `yaml:"debug,omitempty"`
	DC        any          `yaml:"dc,omitempty"`
	Workers   any          `yaml:"workers,omitempty"`
	AppID     any          `yaml:"id"`
	AdminIDs  []any        `yaml:"adminIDs,omitempty"`
	WhiteIDs  []any        `yaml:"whiteIDs,omitempty"`
	LoginMode string       `yaml:"loginMode,omitempty"`
	UserBots  []userBotRaw `yaml:"userBots,omitempty"`
	Download  Download     `yaml:"download,omitempty"`
}

type userBotRaw struct {
	Phone     string `yaml:"phone,omitempty"`
	Password  string `yaml:"password,omitempty"`
	UserID    any    `yaml:"userID,omitempty"`
	DC        any    `yaml:"dc,omitempty"`
	LoginMode string `yaml:"loginMode,omitempty"`
}

func (conf *Conf) UnmarshalYAML(value *yaml.Node) error {
	var raw confRaw
	if err := value.Decode(&raw); err != nil {
		return err
	}

	appID, err := parseInt32Field(raw.AppID, "id")
	if err != nil {
		return err
	}
	dc, err := parseIntField(raw.DC, "dc")
	if err != nil {
		return err
	}
	workers, err := parseIntField(raw.Workers, "workers")
	if err != nil {
		return err
	}
	adminIDs, err := parseInt64SliceField(raw.AdminIDs, "adminIDs")
	if err != nil {
		return err
	}
	whiteIDs, err := parseInt64SliceField(raw.WhiteIDs, "whiteIDs")
	if err != nil {
		return err
	}
	loginMode, err := normalizeLoginMode(raw.LoginMode, "loginMode")
	if err != nil {
		return err
	}
	userBots, err := parseUserBots(raw.UserBots)
	if err != nil {
		return err
	}
	botTokens, err := parseStringSliceField(raw.BotTokens, "botTokens")
	if err != nil {
		return err
	}

	*conf = Conf{
		AppHash:   raw.AppHash,
		BotTokens: botTokens,
		Proxy:     raw.Proxy,
		Debug:     raw.Debug,
		DC:        dc,
		Workers:   workers,
		AppID:     appID,
		AdminIDs:  adminIDs,
		WhiteIDs:  whiteIDs,
		LoginMode: loginMode,
		UserBots:  userBots,
		Download:  raw.Download,
	}
	return nil
}

func parseStringSliceField(v any, field string) ([]string, error) {
	if v == nil {
		return nil, nil
	}
	switch value := v.(type) {
	case string:
		src := strings.TrimSpace(value)
		if src == "" {
			return nil, nil
		}
		return []string{src}, nil
	case []any:
		result := make([]string, 0, len(value))
		for idx, item := range value {
			str, ok := item.(string)
			if !ok {
				return nil, fmt.Errorf("字段 %s[%d] 类型 %T 不支持，需为字符串", field, idx, item)
			}
			str = strings.TrimSpace(str)
			if str != "" {
				result = append(result, str)
			}
		}
		if len(result) == 0 {
			return nil, nil
		}
		return result, nil
	default:
		return nil, fmt.Errorf("字段 %s 类型 %T 不支持，需为字符串或字符串数组", field, v)
	}
}

func parseStringListNode(node yaml.Node, field string) ([]string, error) {
	switch node.Kind {
	case 0:
		return nil, nil
	case yaml.ScalarNode:
		src := strings.TrimSpace(node.Value)
		if src == "" {
			return nil, nil
		}
		return []string{src}, nil
	case yaml.SequenceNode:
		result := make([]string, 0, len(node.Content))
		for idx, item := range node.Content {
			if item.Kind != yaml.ScalarNode {
				return nil, fmt.Errorf("字段 %s[%d] 类型不支持，需为字符串", field, idx)
			}
			str := strings.TrimSpace(item.Value)
			if str != "" {
				result = append(result, str)
			}
		}
		if len(result) == 0 {
			return nil, nil
		}
		return result, nil
	default:
		return nil, fmt.Errorf("字段 %s 类型不支持，需为字符串或字符串数组", field)
	}
}

type downloadChannelRaw struct {
	ID                  any      `yaml:"id"`
	FromMessageID       any      `yaml:"fromMessageID"`
	User                string   `yaml:"user,omitempty"`
	Join                string   `yaml:"join,omitempty"`
	Dir                 string   `yaml:"dir,omitempty"`
	Types               []string `yaml:"types,omitempty"`
	RequireNameContains []string `yaml:"requireNameContains,omitempty"`
	MinSize             any      `yaml:"minSize,omitempty"`
	MaxSize             any      `yaml:"maxSize,omitempty"`
	ForceJoin           bool     `yaml:"forceJoin,omitempty"`
}

func (ch *DownloadChannel) UnmarshalYAML(value *yaml.Node) error {
	var raw downloadChannelRaw
	if err := value.Decode(&raw); err != nil {
		return err
	}

	id, err := parseInt64Field(raw.ID, "download.channels.id")
	if err != nil {
		return err
	}
	fromID, err := parseInt32Field(raw.FromMessageID, "download.channels.fromMessageID")
	if err != nil {
		return err
	}
	minSize, err := parseSizeField(raw.MinSize, "download.channels.minSize")
	if err != nil {
		return err
	}
	maxSize, err := parseSizeField(raw.MaxSize, "download.channels.maxSize")
	if err != nil {
		return err
	}
	if minSize > 0 && maxSize > 0 && minSize > maxSize {
		return fmt.Errorf("download.channels.minSize 不能大于 download.channels.maxSize")
	}

	ch.ID = id
	ch.FromMessageID = fromID
	ch.User = strings.TrimSpace(raw.User)
	ch.Join = strings.TrimSpace(raw.Join)
	ch.Dir = strings.TrimSpace(raw.Dir)
	ch.Types = raw.Types
	ch.RequireNameContains = raw.RequireNameContains
	ch.MinSize = minSize
	ch.MaxSize = maxSize
	ch.ForceJoin = raw.ForceJoin
	return nil
}

func parseUserBots(raws []userBotRaw) ([]UserBot, error) {
	if len(raws) == 0 {
		return nil, nil
	}
	bots := make([]UserBot, 0, len(raws))
	for idx, raw := range raws {
		uid, err := parseInt64Field(raw.UserID, fmt.Sprintf("userBots[%d].userID", idx))
		if err != nil {
			return nil, err
		}
		dc, err := parseIntField(raw.DC, fmt.Sprintf("userBots[%d].dc", idx))
		if err != nil {
			return nil, err
		}
		loginMode, err := normalizeLoginMode(raw.LoginMode, fmt.Sprintf("userBots[%d].loginMode", idx))
		if err != nil {
			return nil, err
		}
		bots = append(bots, UserBot{
			Name:      fmt.Sprintf("user%d", idx+1),
			Phone:     strings.TrimSpace(raw.Phone),
			Password:  raw.Password,
			UserID:    uid,
			DC:        dc,
			LoginMode: loginMode,
		})
	}
	return bots, nil
}

func normalizeLoginMode(value, field string) (string, error) {
	value = strings.ToLower(strings.TrimSpace(value))
	switch value {
	case "":
		return "", nil
	case loginModeQR, "qrcode", "scan":
		return loginModeQR, nil
	case loginModePhone:
		return loginModePhone, nil
	default:
		return "", fmt.Errorf("字段 %s 值 %q 不支持，需为 qr 或 phone", field, value)
	}
}

func (conf *Conf) EffectiveLoginMode(account UserBot) string {
	if mode := strings.ToLower(strings.TrimSpace(account.LoginMode)); mode != "" {
		return mode
	}
	if mode := strings.ToLower(strings.TrimSpace(conf.LoginMode)); mode != "" {
		return mode
	}
	return loginModeQR
}

func (conf *Conf) EffectiveUserBots() []UserBot {
	if len(conf.UserBots) > 0 {
		return conf.UserBots
	}
	return []UserBot{{
		Name: "default",
		DC:   conf.DC,
	}}
}

func (conf *Conf) EffectiveDownloadUserBots() []UserBot {
	return conf.EffectiveUserBots()
}

func parseSizeField(v any, field string) (int64, error) {
	if v == nil {
		return 0, nil
	}
	switch value := v.(type) {
	case string:
		return parseSizeString(value, field)
	default:
		parsed, err := parseInt64Any(v, field)
		if err != nil {
			return 0, err
		}
		if parsed < 0 {
			return 0, fmt.Errorf("字段 %s 不能为负数", field)
		}
		return parsed, nil
	}
}

func parseSizeString(src, field string) (int64, error) {
	src = strings.TrimSpace(src)
	if src == "" {
		return 0, nil
	}
	lower := strings.ToLower(strings.ReplaceAll(src, " ", ""))
	units := []struct {
		suffix string
		value  float64
	}{
		{"tib", 1024 * 1024 * 1024 * 1024},
		{"tb", 1024 * 1024 * 1024 * 1024},
		{"gib", 1024 * 1024 * 1024},
		{"gb", 1024 * 1024 * 1024},
		{"mib", 1024 * 1024},
		{"mb", 1024 * 1024},
		{"kib", 1024},
		{"kb", 1024},
		{"b", 1},
	}
	multiplier := float64(1)
	number := lower
	for _, unit := range units {
		if strings.HasSuffix(lower, unit.suffix) {
			multiplier = unit.value
			number = strings.TrimSuffix(lower, unit.suffix)
			break
		}
	}
	parsed, err := strconv.ParseFloat(number, 64)
	if err != nil {
		return 0, fmt.Errorf("字段 %s 值 %q 不是有效文件大小", field, src)
	}
	if parsed < 0 {
		return 0, fmt.Errorf("字段 %s 不能为负数", field)
	}
	size := parsed * multiplier
	if size > float64(int64(^uint64(0)>>1)) {
		return 0, fmt.Errorf("字段 %s 值 %q 超出范围", field, src)
	}
	return int64(size), nil
}

func parseIntField(v any, field string) (int, error) {
	if v == nil {
		return 0, nil
	}
	parsed, err := parseInt64Any(v, field)
	if err != nil {
		return 0, err
	}
	return int(parsed), nil
}

func parseInt32Field(v any, field string) (int32, error) {
	if v == nil {
		return 0, nil
	}
	parsed, err := parseInt64Any(v, field)
	if err != nil {
		return 0, err
	}
	return int32(parsed), nil
}

func parseInt64Field(v any, field string) (int64, error) {
	if v == nil {
		return 0, nil
	}
	return parseInt64Any(v, field)
}

func parseInt64SliceField(values []any, field string) ([]int64, error) {
	if len(values) == 0 {
		return nil, nil
	}
	result := make([]int64, 0, len(values))
	for idx, value := range values {
		parsed, err := parseInt64Any(value, fmt.Sprintf("%s[%d]", field, idx))
		if err != nil {
			return nil, err
		}
		result = append(result, parsed)
	}
	return result, nil
}

func parseInt64Any(v any, field string) (int64, error) {
	switch value := v.(type) {
	case int:
		return int64(value), nil
	case int8:
		return int64(value), nil
	case int16:
		return int64(value), nil
	case int32:
		return int64(value), nil
	case int64:
		return value, nil
	case uint:
		return int64(value), nil
	case uint8:
		return int64(value), nil
	case uint16:
		return int64(value), nil
	case uint32:
		return int64(value), nil
	case uint64:
		return int64(value), nil
	case string:
		src := strings.TrimSpace(value)
		if src == "" {
			return 0, nil
		}
		parsed, err := strconv.ParseInt(src, 10, 64)
		if err != nil {
			return 0, fmt.Errorf("字段 %s 值 %q 不是有效整数", field, value)
		}
		return parsed, nil
	default:
		return 0, fmt.Errorf("字段 %s 类型 %T 不支持，需为数字或字符串数字", field, v)
	}
}

// loadConf 从指定配置文件路径加载 YAML 配置。
// 如果文件不存在或解析失败, 将返回错误
func loadConf(configPath string) (*Conf, error) {
	configPath = strings.TrimSpace(configPath)
	if configPath == "" {
		return nil, fmt.Errorf("配置文件路径为空")
	}

	bytes, err := os.ReadFile(configPath)
	if err != nil {
		log.Printf("读取配置文件错误: path=%s err=%+v", configPath, err)
		return nil, err
	}

	var conf Conf
	if err := yaml.Unmarshal(bytes, &conf); err != nil {
		log.Printf("解析配置文件错误: path=%s err=%+v", configPath, err)
		return nil, err
	}

	if conf.Download.OutputDir == "" {
		conf.Download.OutputDir = "downloads"
	}

	return &conf, nil
}

// saveConf 将当前配置保存到指定配置文件。
// 常用于在程序运行过程中动态更新配置（如通过 Bot 命令添加白名单）
func saveConf(conf *Conf, configPath string) error {
	configPath = strings.TrimSpace(configPath)
	if configPath == "" {
		return fmt.Errorf("配置文件路径为空")
	}

	bytes, err := yaml.Marshal(conf)
	if err != nil {
		log.Printf("序列化配置文件错误: path=%s err=%+v", configPath, err)
		return err
	}

	if err := os.WriteFile(configPath, bytes, 0644); err != nil {
		log.Printf("写入配置文件错误: path=%s err=%+v", configPath, err)
		return err
	}
	return nil
}
