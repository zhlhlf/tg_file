package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/amarnathcjd/gogram/telegram"
	qrcode "github.com/skip2/go-qrcode"
)

func (infos *Infos) clientNameForTask(task DownloadChannel) (string, *telegram.Client) {
	user := strings.TrimSpace(task.User)
	if user != "" {
		if client, ok := infos.UserClients[user]; ok {
			return user, client
		}
		return "", nil
	}
	if infos.DefaultUserName != "" {
		if client, ok := infos.UserClients[infos.DefaultUserName]; ok {
			return infos.DefaultUserName, client
		}
	}
	if infos.UserClient != nil {
		// we don't have the name for single UserClient, try find by pointer
		for name, c := range infos.UserClients {
			if c == infos.UserClient {
				return name, c
			}
		}
		return "default", infos.UserClient
	}
	for name, client := range infos.UserClients {
		if client != nil {
			return name, client
		}
	}
	return "", nil
}

func (infos *Infos) currentAdminUserID() int64 {
	if infos == nil || infos.Conf == nil {
		return 0
	}
	if infos.UserClient != nil {
		if me, err := infos.UserClient.GetMe(); err == nil && me != nil && me.ID != 0 {
			return me.ID
		}
	}
	if infos.DefaultUserName != "" {
		if client := infos.UserClients[infos.DefaultUserName]; client != nil {
			if me, err := client.GetMe(); err == nil && me != nil && me.ID != 0 {
				return me.ID
			}
		}
	}
	for _, client := range infos.UserClients {
		if client == nil {
			continue
		}
		if me, err := client.GetMe(); err == nil && me != nil && me.ID != 0 {
			return me.ID
		}
	}
	return 0
}

// tryJoinChannel 使用 JoinChannel 按用户名、邀请链接或可解析 peer 加入频道
func tryJoinChannel(client *telegram.Client, joinTarget string) error {
	joinTarget = strings.TrimSpace(joinTarget)
	if joinTarget == "" {
		return fmt.Errorf("缺少 join 目标，无法强制加入频道")
	}
	_, err := client.JoinChannel(joinTarget)
	return err
}

func sanitizeSessionName(name string) string {
	name = strings.TrimSpace(strings.ToLower(name))
	if name == "" {
		return "default"
	}
	b := strings.Builder{}
	for _, r := range name {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9', r == '_', r == '-':
			b.WriteRune(r)
		case r == ' ':
			b.WriteRune('_')
		}
	}
	if b.Len() == 0 {
		return "default"
	}
	return b.String()
}

func (infos *Infos) userClientConf(name string, dc int) telegram.ClientConfig {
	tag := sanitizeSessionName(name)
	conf := botConf("user_" + tag)
	if dc != 0 {
		conf.DataCenter = dc
	}
	return conf
}

func (infos *Infos) loginViaTerminal(client *telegram.Client, account UserBot) error {
	reader := bufio.NewReader(os.Stdin)
	phone := strings.TrimSpace(account.Phone)
	if phone == "" {
		fmt.Printf("请输入 UserBot[%s] 的手机号(带国家码, 如 +8613800000000): ", account.Name)
		value, readErr := reader.ReadString('\n')
		if readErr != nil {
			return readErr
		}
		phone = strings.TrimSpace(value)
		if phone == "" {
			return errors.New("手机号为空，无法登录")
		}
	}
	if !strings.HasPrefix(phone, "+") {
		phone = "+" + phone
	}
	log.Printf("UserBot[%s] 未登录，开始终端登录流程: %s", account.Name, phone)
	sent, err := client.AuthSendCode(phone, client.AppID(), client.AppHash(), &telegram.CodeSettings{
		AllowAppHash:  true,
		CurrentNumber: true,
	})
	if err != nil {
		return fmt.Errorf("发送验证码失败: %w", err)
	}

	codeHash := ""
	switch resp := sent.(type) {
	case *telegram.AuthSentCodeSuccess:
		log.Printf("UserBot[%s] 使用 future auth token 直接登录成功", account.Name)
		if saveErr := client.SaveSession(true); saveErr != nil {
			log.Printf("UserBot[%s] 保存 session 失败: %v", account.Name, saveErr)
		}
		return nil
	case *telegram.AuthSentCodePaymentRequired:
		return fmt.Errorf("Telegram 要求先购买 Premium 才能向 %s 发送验证码: store=%s currency=%s amount=%d support=%s",
			phone, resp.StoreProduct, resp.Currency, resp.Amount, resp.SupportEmailAddress)
	case *telegram.AuthSentCodeObj:
		codeHash = resp.PhoneCodeHash
		log.Printf("UserBot[%s] 验证码投递方式: %s (type=%T)", account.Name, describeSentCodeType(resp.Type), resp.Type)
		if next := describeNextCodeType(resp.NextType); next != "" {
			log.Printf("UserBot[%s] 下一次可用投递方式: %s (timeout: %ds)", account.Name, next, resp.Timeout)
		}
		fmt.Println(sentCodeHint(resp.Type, phone))
	default:
		return fmt.Errorf("无法识别的验证码发送结果: %T", sent)
	}
	if codeHash == "" {
		return errors.New("未获取到 phone_code_hash，无法继续登录")
	}

	opts := &telegram.LoginOptions{
		CodeHash: codeHash,
		CodeCallback: func() (string, error) {
			fmt.Printf("请输入 UserBot[%s] 的验证码: ", account.Name)
			code, readErr := reader.ReadString('\n')
			if readErr != nil {
				return "", readErr
			}
			var sb strings.Builder
			for _, r := range code {
				if r >= '0' && r <= '9' {
					sb.WriteRune(r)
				}
			}
			value := sb.String()
			if value == "" {
				return "", errors.New("验证码为空")
			}
			return value, nil
		},
		PasswordCallback: func() (string, error) {
			if account.Password != "" {
				return account.Password, nil
			}
			fmt.Printf("请输入 UserBot[%s] 的 2FA 密码: ", account.Name)
			pass, readErr := reader.ReadString('\n')
			if readErr != nil {
				return "", readErr
			}
			pass = strings.TrimSpace(pass)
			if pass == "" {
				return "", errors.New("2FA 密码为空")
			}
			return pass, nil
		},
		MaxRetries: 3,
	}
	auth, err := telegram.CodeAuthAttempt(client, phone, opts, opts.MaxRetries)
	if err != nil {
		return err
	}
	if saveErr := client.SaveSession(true); saveErr != nil {
		log.Printf("UserBot[%s] 保存 session 失败: %v", account.Name, saveErr)
	}
	switch auth.(type) {
	case *telegram.AuthAuthorizationObj:
		return nil
	case *telegram.AuthAuthorizationSignUpRequired:
		return errors.New("该手机号尚未注册 Telegram，请先在官方 App 注册")
	default:
		return fmt.Errorf("登录返回异常: %T", auth)
	}
}

func (infos *Infos) loginViaQR(client *telegram.Client, account UserBot) error {
	reader := bufio.NewReader(os.Stdin)
	passwordCallback := func() (string, error) {
		if account.Password != "" {
			return account.Password, nil
		}
		fmt.Printf("请输入 UserBot[%s] 的 2FA 密码: ", account.Name)
		pass, readErr := reader.ReadString('\n')
		if readErr != nil {
			return "", readErr
		}
		pass = strings.TrimSpace(pass)
		if pass == "" {
			return "", errors.New("2FA 密码为空")
		}
		return pass, nil
	}

	qr, err := client.QRLogin(telegram.QrOptions{
		PasswordCallback: passwordCallback,
		OnWrongPassword: func(attempt, maxRetries int) bool {
			fmt.Printf("2FA 密码错误 (%d/%d)，请重试\n", attempt, maxRetries)
			return true
		},
		Timeout:    120,
		MaxRetries: 3,
	})
	if err != nil {
		return fmt.Errorf("生成登录二维码失败: %w", err)
	}
	if authorized, _ := client.IsAuthorized(); authorized {
		if saveErr := client.SaveSession(true); saveErr != nil {
			log.Printf("UserBot[%s] 保存 session 失败: %v", account.Name, saveErr)
		}
		log.Printf("UserBot[%s] 已通过二维码授权", account.Name)
		return nil
	}

	sessionsDir := filepath.Join(infos.FilesPath, "sessions")
	if err := os.MkdirAll(sessionsDir, 0755); err != nil {
		return fmt.Errorf("创建 sessions 目录失败: %w", err)
	}
	qrPath := filepath.Join(sessionsDir, fmt.Sprintf("%s_qr.png", sanitizeSessionName(account.Name)))
	done := make(chan struct{})
	defer close(done)
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)
	defer signal.Stop(sigCh)
	go func() {
		select {
		case <-sigCh:
			_ = os.Remove(qrPath)
			os.Exit(1)
		case <-done:
		}
	}()
	defer func() {
		if rmErr := os.Remove(qrPath); rmErr != nil && !os.IsNotExist(rmErr) {
			log.Printf("UserBot[%s] 删除二维码图片失败: %v", account.Name, rmErr)
		}
	}()

	for attempt := 1; attempt <= 5; attempt++ {
		png, err := qr.ExportAsPng()
		if err != nil {
			return fmt.Errorf("导出二维码 PNG 失败: %w", err)
		}
		if err := os.WriteFile(qrPath, png, 0644); err != nil {
			return fmt.Errorf("写入二维码 PNG 失败: %w", err)
		}
		log.Printf("UserBot[%s] 请使用手机 Telegram 扫描二维码登录", account.Name)
		fmt.Printf("二维码图片: %s\n", qrPath)
		fmt.Printf("二维码链接: %s\n", qr.Url())
		if stdoutIsTerminal() {
			fmt.Println("请直接扫描下面的二维码：")
			if qrErr := printQRToTerminal(qr.Url()); qrErr != nil {
				log.Printf("UserBot[%s] 终端二维码渲染失败: %v，请扫描图片 %s", account.Name, qrErr, qrPath)
			}
		} else {
			fmt.Println("当前输出不是终端，请打开二维码图片扫描。")
		}
		fmt.Printf("等待扫码 (第 %d/5 次, 超时 120 秒)...\n", attempt)

		err = qr.WaitLogin()
		if err == nil {
			if saveErr := client.SaveSession(true); saveErr != nil {
				log.Printf("UserBot[%s] 保存 session 失败: %v", account.Name, saveErr)
			}
			log.Printf("UserBot[%s] 扫码登录成功", account.Name)
			return nil
		}
		lowerErr := strings.ToLower(err.Error())
		if strings.Contains(lowerErr, "scanning again") || strings.Contains(lowerErr, "timeout") || qr.IsExpired() {
			if attempt == 5 {
				return fmt.Errorf("二维码登录超时: %w", err)
			}
			log.Printf("UserBot[%s] 二维码已失效/需要重新扫描，正在刷新", account.Name)
			if renewErr := qr.Renew(); renewErr != nil {
				return fmt.Errorf("刷新二维码失败: %w", renewErr)
			}
			continue
		}
		return fmt.Errorf("二维码登录失败: %w", err)
	}
	return errors.New("二维码登录失败")
}

func stdoutIsTerminal() bool {
	info, err := os.Stdout.Stat()
	if err != nil {
		return false
	}
	return info.Mode()&os.ModeCharDevice != 0
}

func printQRToTerminal(content string) error {
	text, err := renderQRToTerminal(content)
	if err != nil {
		return err
	}
	fmt.Print(text)
	return nil
}

func renderQRToTerminal(content string) (string, error) {
	q, err := qrcode.New(content, qrcode.Low)
	if err != nil {
		return "", err
	}
	q.DisableBorder = true
	bitmap := q.Bitmap()
	if len(bitmap) == 0 || len(bitmap[0]) == 0 {
		return "", errors.New("二维码矩阵为空")
	}

	const quietZone = 4
	rows := len(bitmap) + quietZone*2
	cols := len(bitmap[0]) + quietZone*2
	module := func(row, col int) bool {
		row -= quietZone
		col -= quietZone
		if row < 0 || col < 0 || row >= len(bitmap) || col >= len(bitmap[row]) {
			return false
		}
		return bitmap[row][col]
	}

	var out strings.Builder
	for row := 0; row < rows; row += 2 {
		var line strings.Builder
		var lastTop, lastBottom bool
		colorSet := false
		for col := 0; col < cols; col++ {
			top := module(row, col)
			bottom := false
			if row+1 < rows {
				bottom = module(row+1, col)
			}
			if !colorSet || top != lastTop || bottom != lastBottom {
				line.WriteString(qrCellColor(top, bottom))
				lastTop, lastBottom = top, bottom
				colorSet = true
			}
			line.WriteString("▀")
		}
		line.WriteString("\x1b[0m\n")
		out.WriteString(line.String())
	}
	return out.String(), nil
}

func qrCellColor(topDark, bottomDark bool) string {
	switch {
	case topDark && bottomDark:
		return "\x1b[30;40m"
	case topDark:
		return "\x1b[30;107m"
	case bottomDark:
		return "\x1b[97;40m"
	default:
		return "\x1b[97;107m"
	}
}

func describeSentCodeType(codeType telegram.AuthSentCodeType) string {
	switch t := codeType.(type) {
	case *telegram.AuthSentCodeTypeApp:
		return fmt.Sprintf("Telegram 会话内(App，验证码长度 %d)", t.Length)
	case *telegram.AuthSentCodeTypeSms:
		return fmt.Sprintf("短信 SMS(长度 %d)", t.Length)
	case *telegram.AuthSentCodeTypeSmsWord:
		return fmt.Sprintf("短信 SMS 单词(开头 %q)", t.Beginning)
	case *telegram.AuthSentCodeTypeSmsPhrase:
		return fmt.Sprintf("短信 SMS 短语(开头 %q)", t.Beginning)
	case *telegram.AuthSentCodeTypeCall:
		return fmt.Sprintf("语音电话 Call(长度 %d)", t.Length)
	case *telegram.AuthSentCodeTypeFlashCall:
		return fmt.Sprintf("闪信 FlashCall(pattern %s)", t.Pattern)
	case *telegram.AuthSentCodeTypeMissedCall:
		return fmt.Sprintf("未接来电 MissedCall(prefix %s，长度 %d)", t.Prefix, t.Length)
	case *telegram.AuthSentCodeTypeEmailCode:
		return fmt.Sprintf("登录邮箱(%s，长度 %d)", t.EmailPattern, t.Length)
	case *telegram.AuthSentCodeTypeFirebaseSms:
		return fmt.Sprintf("Firebase SMS(长度 %d)", t.Length)
	case *telegram.AuthSentCodeTypeFragmentSms:
		return fmt.Sprintf("Fragment SMS(url %s，长度 %d)", t.URL, t.Length)
	case *telegram.AuthSentCodeTypeSetUpEmailRequired:
		return "需要先设置登录邮箱"
	default:
		return fmt.Sprintf("%T", codeType)
	}
}

func describeNextCodeType(codeType telegram.AuthCodeType) string {
	switch codeType {
	case telegram.AuthCodeTypeSms:
		return "短信 SMS"
	case telegram.AuthCodeTypeCall:
		return "语音电话 Call"
	case telegram.AuthCodeTypeFlashCall:
		return "闪信 FlashCall"
	case telegram.AuthCodeTypeMissedCall:
		return "未接来电 MissedCall"
	case telegram.AuthCodeTypeFragmentSms:
		return "Fragment SMS"
	default:
		return ""
	}
}

func sentCodeHint(codeType telegram.AuthSentCodeType, phone string) string {
	switch codeType.(type) {
	case *telegram.AuthSentCodeTypeApp:
		return "验证码已发送到该账号已登录的 Telegram 会话，请在 Telegram 官方服务号 “Telegram” 的聊天中查看（不是短信）。"
	case *telegram.AuthSentCodeTypeSms, *telegram.AuthSentCodeTypeSmsWord, *telegram.AuthSentCodeTypeSmsPhrase:
		return fmt.Sprintf("验证码已通过短信发送到 %s，请查收短信。", phone)
	case *telegram.AuthSentCodeTypeCall:
		return fmt.Sprintf("Telegram 将通过语音电话播报验证码，请接听 %s 的来电。", phone)
	case *telegram.AuthSentCodeTypeFlashCall:
		return "Telegram 将使用闪信电话发送验证码，请留意来电号码。"
	case *telegram.AuthSentCodeTypeMissedCall:
		return "Telegram 将使用未接来电发送验证码，请留意来电号码的后几位。"
	case *telegram.AuthSentCodeTypeEmailCode:
		return "验证码已发送到该账号配置的登录邮箱，请查收邮件。"
	case *telegram.AuthSentCodeTypeFirebaseSms:
		return "验证码需要 Firebase SMS 接收，第三方客户端可能无法收到，建议使用官方 App 或二维码登录。"
	case *telegram.AuthSentCodeTypeFragmentSms:
		return "验证码需要通过 Fragment 获取，请按 Telegram 提示打开 Fragment 页面查看。"
	case *telegram.AuthSentCodeTypeSetUpEmailRequired:
		return "该账号需要先设置登录邮箱，第三方客户端无法继续。"
	default:
		return "请根据 Telegram 的提示获取验证码。"
	}
}

func (infos *Infos) initUserClientsForDownloadOnly() error {
	accounts := infos.Conf.EffectiveDownloadUserBots()
	if len(accounts) == 0 {
		loaded := infos.loadSessionsDirClients()
		if len(loaded) > 0 {
			return nil
		}
		return errors.New("未配置 userBots，且默认账号为空")
	}

	type userStartupResult struct {
		account UserBot
		client  *telegram.Client
		me      *telegram.UserObj
		err     error
	}

	infos.Mutex.Lock()
	if infos.UserClients == nil {
		infos.UserClients = make(map[string]*telegram.Client, len(accounts))
	}
	if infos.UserClientIDs == nil {
		infos.UserClientIDs = make(map[string]int64, len(accounts))
	}
	infos.Mutex.Unlock()

	results := make([]userStartupResult, len(accounts))
	for idx, origAccount := range accounts {
		account := origAccount
		phone := strings.TrimSpace(account.Phone)
		if phone != "" {
			account.Name = sanitizeSessionName(phone)
		} else {
			account.Name = sanitizeSessionName(fmt.Sprintf("user%d", idx+1))
		}

		client, err := telegram.NewClient(infos.userClientConf(account.Name, account.DC))
		if err != nil {
			results[idx] = userStartupResult{account: account, err: fmt.Errorf("创建 UserBot[%s] 失败: %w", account.Name, err)}
			continue
		}
		if err = client.Connect(); err != nil {
			results[idx] = userStartupResult{account: account, err: fmt.Errorf("连接 UserBot[%s] 失败: %w", account.Name, err)}
			continue
		}

		me, meErr := client.GetMe()
		if meErr != nil {
			if strings.Contains(strings.ToUpper(meErr.Error()), "AUTH_KEY_UNREGISTERED") {
				loginMode := infos.Conf.EffectiveLoginMode(account)
				log.Printf("UserBot[%s] 未登录，登录方式: %s", account.Name, loginMode)
				switch loginMode {
				case loginModePhone:
					err = infos.loginViaTerminal(client, account)
				default:
					err = infos.loginViaQR(client, account)
				}
				if err != nil {
					results[idx] = userStartupResult{account: account, err: fmt.Errorf("UserBot[%s] 登录失败: %w", account.Name, err)}
					continue
				}
				me, meErr = client.GetMe()
			}
			if meErr != nil {
				results[idx] = userStartupResult{account: account, err: fmt.Errorf("获取 UserBot[%s] 信息失败: %w", account.Name, meErr)}
				continue
			}
		}

		if account.UserID != 0 && me.ID != account.UserID {
			results[idx] = userStartupResult{account: account, err: fmt.Errorf("UserBot[%s] 账号不匹配: 配置 %d, 实际 %d", account.Name, account.UserID, me.ID)}
			continue
		}

		results[idx] = userStartupResult{account: account, client: client, me: me}
	}

	failCount := 0
	for _, result := range results {
		if result.err != nil {
			log.Printf("%v", result.err)
			failCount++
			continue
		}
		if result.client == nil || result.me == nil {
			continue
		}
		infos.Mutex.Lock()
		infos.UserClients[result.account.Name] = result.client
		infos.UserClientIDs[result.account.Name] = result.me.ID
		infos.Mutex.Unlock()
	}

	for idx, account := range accounts {
		name := strings.TrimSpace(account.Phone)
		if name != "" {
			name = sanitizeSessionName(name)
		} else {
			name = sanitizeSessionName(fmt.Sprintf("user%d", idx+1))
		}
		infos.Mutex.RLock()
		client := infos.UserClients[name]
		infos.Mutex.RUnlock()
		if client != nil {
			infos.Mutex.Lock()
			infos.DefaultUserName = name
			infos.UserClient = client
			infos.Mutex.Unlock()
			break
		}
	}

	if infos.UserClient == nil {
		if failCount > 0 {
			return errors.New("所有 UserBot 初始化失败")
		}
		return errors.New("未找到可用 UserBot 客户端")
	}
	infos.Status.Store(3)
	return nil
}

// loadSessionsDirClients 扫描 sessions/ 目录并加载所有以 .session 结尾的会话文件为 UserClients
func (infos *Infos) loadSessionsDirClients() map[string]*telegram.Client {
	sessionsDir := filepath.Join(infos.FilesPath, "sessions")
	if err := os.MkdirAll(sessionsDir, 0755); err != nil {
		log.Printf("创建 sessions 目录失败: %v", err)
		return nil
	}
	files, err := os.ReadDir(sessionsDir)
	if err != nil {
		log.Printf("读取 sessions 目录失败: %v", err)
		return nil
	}
	loaded := make(map[string]*telegram.Client)
	for _, fi := range files {
		if fi.IsDir() {
			continue
		}
		name := fi.Name()
		if !strings.HasSuffix(name, ".session") {
			continue
		}
		base := strings.TrimSuffix(name, ".session")
		// only consider user sessions (prefix user) to avoid loading bot session here
		if !strings.HasPrefix(strings.ToLower(base), "user") {
			continue
		}
		tag := strings.TrimPrefix(base, "user_")
		if tag == "" {
			tag = "default"
		}
		// create client using same botConf naming
		client, err := telegram.NewClient(infos.userClientConf(base, 0))
		if err != nil {
			log.Printf("为会话 %s 创建客户端失败: %v", name, err)
			continue
		}
		if err := client.Connect(); err != nil {
			log.Printf("连接会话 %s 的客户端失败: %v", name, err)
			continue
		}
		me, meErr := client.GetMe()
		if meErr != nil {
			log.Printf("获取会话 %s 用户信息失败: %v", name, meErr)
			continue
		}
		infos.Mutex.Lock()
		if infos.UserClients == nil {
			infos.UserClients = make(map[string]*telegram.Client)
		}
		infos.UserClients[tag] = client
		if infos.UserClientIDs == nil {
			infos.UserClientIDs = make(map[string]int64)
		}
		infos.UserClientIDs[tag] = me.ID
		if infos.DefaultUserName == "" {
			infos.DefaultUserName = tag
			infos.UserClient = client
		}
		infos.Mutex.Unlock()
		log.Printf("从 sessions 加载 UserBot: %s uid: %d", base, me.ID)
		loaded[tag] = client
	}
	return loaded
}

// startBot 创建并连接所有 Bot 客户端, 注册消息处理器并设置命令菜单
func (infos *Infos) startBot() (err error) {
	clients := make([]*telegram.Client, 0, len(infos.Conf.BotTokens))
	relayBotIDs := make([]int64, 0, len(infos.Conf.BotTokens))
	relayBotLabels := make([]string, 0, len(infos.Conf.BotTokens))
	relayBotTargets := make([]string, 0, len(infos.Conf.BotTokens))
	type botStartupResult struct {
		client *telegram.Client
		me     *telegram.UserObj
		err    error
	}
	results := make([]botStartupResult, len(infos.Conf.BotTokens))
	var wg sync.WaitGroup
	initSem := make(chan struct{}, 10)
	for idx, token := range infos.Conf.BotTokens {
		wg.Add(1)
		go func(idx int, token string) {
			defer wg.Done()
			initSem <- struct{}{}
			defer func() { <-initSem }()
			token = strings.TrimSpace(token)
			sessionName := fmt.Sprintf("bot_%d", idx+1)
			if parts := strings.SplitN(token, ":", 2); len(parts) > 0 {
				if botID := strings.TrimSpace(parts[0]); botID != "" {
					sessionName = fmt.Sprintf("bot_%s", botID)
				}
			}

			resultCh := make(chan botStartupResult, 1)
			timedOut := make(chan struct{})
			go func() {
				var result botStartupResult
				client, createErr := telegram.NewClient(botConf(sessionName))
				if createErr != nil {
					result.err = fmt.Errorf("创建 Bot[%d] 客户端失败: %w", idx+1, createErr)
					select {
					case resultCh <- result:
					case <-timedOut:
					}
					return
				}
				if connectErr := client.Connect(); connectErr != nil {
					result.err = fmt.Errorf("Bot[%d] 连接失败: %w", idx+1, connectErr)
					select {
					case resultCh <- result:
					case <-timedOut:
					}
					return
				}
				if loginErr := client.LoginBot(token); loginErr != nil {
					result.err = fmt.Errorf("Bot[%d] 登录失败: %w", idx+1, loginErr)
					_ = client.Disconnect()
					select {
					case resultCh <- result:
					case <-timedOut:
					}
					return
				}
				me, meErr := client.GetMe()
				if meErr != nil {
					result.err = fmt.Errorf("获取 Bot[%d] 信息失败: %w", idx+1, meErr)
					_ = client.Disconnect()
					select {
					case resultCh <- result:
					case <-timedOut:
					}
					return
				}
				result.client = client
				result.me = me
				select {
				case resultCh <- result:
				case <-timedOut:
					_ = client.Disconnect()
				}
			}()

			select {
			case result := <-resultCh:
				results[idx] = result
				return
			case <-time.After(10 * time.Second):
				close(timedOut)
				results[idx].err = fmt.Errorf("Bot[%d] 初始化超过 10 秒，已跳过", idx+1)
				warnf("Bot[%d] 初始化超时: session: %s timeout: 10s", idx+1, sessionName)
				return
			}
		}(idx, token)
	}
	wg.Wait()
	totalBots := len(results)
	successCount := 0

	for idx, result := range results {
		if result.err != nil {
			warnf("Bot[%d] 初始化失败: %v", idx+1, result.err)
			continue
		}
		successCount++
	}
	log.Printf("Bot 初始化完成: 成功 %d/%d", successCount, totalBots)

	for idx, result := range results {
		if result.err != nil {
			if strings.Contains(result.err.Error(), "初始化超过 10 秒") {
				continue
			}
			for _, started := range results {
				if started.client != nil {
					_ = started.client.Disconnect()
				}
			}
			return result.err
		}
		client := result.client
		me := result.me
		client.On(telegram.OnMessage, handleRelayInboxCapture)
		if len(clients) == 0 {
			client.On(telegram.OnMessage, handleBotCommand)
			infos.setupBotCommands(client)
		}
		clients = append(clients, client)
		relayBotIDs = append(relayBotIDs, me.ID)
		relayBotLabels = append(relayBotLabels, fmt.Sprintf("bot%d", idx+1))
		if me.Username != "" {
			relayBotTargets = append(relayBotTargets, "@"+me.Username)
		} else {
			relayBotTargets = append(relayBotTargets, "")
		}
	}
	if len(clients) == 0 {
		return fmt.Errorf("没有可用 Bot：全部初始化失败或超时")
	}

	infos.Mutex.Lock()
	infos.BotClients = clients
	infos.RelayBotClients = clients
	infos.RelayBotIDs = relayBotIDs
	infos.RelayBotLabels = relayBotLabels
	infos.RelayBotTargets = relayBotTargets
	if len(clients) > 0 {
		infos.BotClient = clients[0]
	}
	infos.Mutex.Unlock()
	return nil
}

func (infos *Infos) setupBotCommands(client *telegram.Client) {
	go func() {
		// 先清空默认的命令列表, 确保没有权限的用户什么也看不到
		_, err := client.SetBotCommands([]*telegram.BotCommand{}, nil)
		if err != nil {
			log.Printf("清空默认命令失败: %+v", err)
		}

		adminID := infos.currentAdminUserID()
		if adminID == 0 {
			log.Printf("当前无可用 UserBot 可用于设置管理员 Bot 命令")
			return
		}
		log.Printf("使用第一个可用 UserBot 作为管理员: %d", adminID)

		userID, err := client.ResolvePeer(adminID)
		if err != nil {
			log.Printf("解析用户 ID 失败: %v", err)
			return
		}
		commands := []*telegram.BotCommand{
			{
				Command:     "qr",
				Description: "获取登录二维码",
			},
			{
				Command:     "phone",
				Description: "输入手机号登录",
			},
			{
				Command:     "code",
				Description: "输入验证码登录(需混入非数字字符)",
			},
			{
				Command:     "pass",
				Description: "输入2FA密码登录",
			},
		}
		commonCommands := []*telegram.BotCommand{
			{
				Command:     "dc",
				Description: "设置客户端默认DC",
			},
			{
				Command:     "allow",
				Description: "添加白名单",
			},
			{
				Command:     "disallow",
				Description: "移除白名单",
			},
			{
				Command:     "add",
				Description: "添加搜索频道",
			},
			{
				Command:     "del",
				Description: "移除搜索频道",
			},
			{
				Command:     "addrule",
				Description: "添加关键词规则",
			},
			{
				Command:     "delrule",
				Description: "移除关键词规则",
			},
			{
				Command:     "list",
				Description: "列出白名单",
			},
			{
				Command:     "info",
				Description: "获取程序运行信息",
			},
			{
				Command:     "proxy",
				Description: "设置代理",
			},
			{
				Command:     "workers",
				Description: "设置并发数",
			},
		}
		commands = append(commands, commonCommands...)

		_, err = client.SetBotCommands(commands, &userID)
		if err != nil {
			log.Printf("设置 Bot 超级管理员命令失败: %+v", err)
			return
		}

		for _, adminID := range infos.Conf.AdminIDs {
			if adminID == infos.currentAdminUserID() {
				continue
			}
			userID, err := client.ResolvePeer(adminID)
			if err != nil {
				log.Printf("解析用户 ID 失败: %v", err)
				continue
			}
			_, err = client.SetBotCommands(commonCommands, &userID)
			if err != nil {
				log.Printf("设置 Bot 管理员命令失败: %+v", err)
				continue
			}
		}
	}()
}

// userBotClient 创建并连接 UserBot 客户端（不执行登录, 仅建立连接）
func (infos *Infos) userBotClient() (err error) {
	conf := botConf("user")
	if infos.Conf.DC != 0 {
		conf.DataCenter = infos.Conf.DC
	}

	client, err := telegram.NewClient(conf)
	if err != nil {
		log.Printf("创建 UserBot 客户端失败: %+v", err)
		return
	}

	// 连接 UserBot
	if err = client.Connect(); err != nil {
		log.Printf("UserBot 连接失败: %+v", err)
		return
	}

	infos.Mutex.Lock()
	infos.UserClient = client
	infos.Mutex.Unlock()

	return err
}

// startUserBot 发起手机号登录流程
func (infos *Infos) startUserBot(phone string) (err error) {
	infos.Mutex.Lock()
	switch infos.Status.Load() {
	case 1, 2:
		// 正在进行验证码或密码输入状态, 不允许重复发起
		infos.Mutex.Unlock()
		err = errors.New("已有登录流程正在进行")
		log.Printf("UserBot 登录失败: %+v", err)
		return err
	case 3:
		// 已登录状态, 若客户端实例丢失则尝试重建
		infos.Mutex.Unlock()
		if infos.UserClient == nil {
			if err := infos.userBotClient(); err != nil {
				log.Printf("UserBot 登录失败: %+v", err)
				infos.resetStatus()
				return err
			}
		}
		return nil
	default:
		// 未登录状态, 开始新的登录流程
		infos.Mutex.Unlock()
		if infos.UserClient == nil {
			if err := infos.userBotClient(); err != nil {
				log.Printf("UserBot 登录失败: %+v", err)
				infos.resetStatus()
				return err
			}
		}
		sendMS(nil, fmt.Sprintf("收到手机号 %s, 正在尝试发送验证码...", phone), nil, 60)

		// 在协程中执行阻塞的登录命令
		go func() {
			status, err := infos.UserClient.Login(phone, &telegram.LoginOptions{
				CodeCallback:     infos.code, // 指定验证码回调函数
				PasswordCallback: infos.pass, // 指定二步验证回调函数
				MaxRetries:       3,
			})
			if err != nil {
				log.Printf("UserBot 登录失败: %+v", err)
				sendMS(nil, fmt.Sprintf("UserBot 登录失败: %+v", err), nil, 60)
				infos.resetStatus()
				return
			}

			if status == true {
				log.Printf("UserBot 登录成功")
				if err := infos.checkStatus(); err != nil {
					log.Printf("UserBot 登录失败: %+v", err)
					infos.resetStatus()
					return
				}
			}
		}()
	}

	return nil
}

// startUserBotQR 发起二维码登录流程
func (infos *Infos) startUserBotQR() (err error) {
	infos.Mutex.Lock()
	switch infos.Status.Load() {
	case 1, 2:
		infos.Mutex.Unlock()
		err = errors.New("已有登录流程正在进行")
		log.Printf("UserBot 登录失败: %+v", err)
		return err
	case 3:
		infos.Mutex.Unlock()
		if infos.UserClient == nil {
			if err := infos.userBotClient(); err != nil {
				log.Printf("UserBot 登录失败: %+v", err)
				infos.resetStatus()
				return err
			}
		}
		return nil
	default:
		infos.Status.Store(1)
		infos.Mutex.Unlock()
		if infos.UserClient == nil {
			if err := infos.userBotClient(); err != nil {
				log.Printf("UserBot 登录失败: %+v", err)
				infos.resetStatus()
				return err
			}
		}
		sendMS(nil, "正在请求登录二维码...", nil, 60)

		// 启动登录流程（会阻塞, 直到登录完成或失败）
		go func() {
			qr, err := infos.UserClient.QRLogin(telegram.QrOptions{
				PasswordCallback: infos.pass,
			})
			if err != nil {
				log.Printf("获取 QR 登录失败: %+v", err)
				if !telegram.MatchError(err, "SESSION_PASSWORD_NEEDED]") {
					sendMS(nil, fmt.Sprintf("获取 QR 登录失败: %+v", err), nil, 60)
					infos.resetStatus()
					return
				}
			}

			png, err := qr.ExportAsPng()
			if err != nil {
				log.Printf("导出 QR PNG 失败: %+v", err)
				return
			}

			src, err := infos.BotClient.UploadFile(png, &telegram.UploadOptions{
				FileName: "qr.png",
			})
			if err != nil {
				log.Printf("上传 QR 文件失败: %+v", err)
				return
			}
			sendMS(nil, src, &telegram.SendOptions{Caption: "请使用手机 Telegram 扫描此二维码登录。二维码有效期 30 秒, 如失效请重新发送 /qr"}, 35)
			err = qr.WaitLogin()
			if err != nil {
				if !strings.Contains(err.Error(), "scanning again") {
					sendMS(nil, fmt.Sprintf("QR 登录失败: %+v", err), nil, 60)
					infos.resetStatus()
					return
				}
			}

			if err := infos.checkStatus(); err != nil {
				log.Printf("UserBot 登录失败: %+v", err)
				infos.resetStatus()
				return
			}
		}()
	}

	return nil
}

// checkStatus 获取当前 UserBot 登录状态并校验 ID 是否合法
func (infos *Infos) checkStatus() (err error) {
	// 登录成功
	me, err := infos.UserClient.GetMe()
	if err != nil {
		log.Printf("获取用户信息失败: %v", err)
		infos.Mutex.Lock()
		infos.Status.Store(0)
		infos.Mutex.Unlock()
		return nil
	}

	infos.Mutex.Lock()
	infos.IDs[me.ID] = ID{IsAdmin: true, IsWhite: true}
	infos.Mutex.Unlock()

	name := me.FirstName + me.LastName
	if me.Username != "" {
		name = "@" + me.Username
	}
	sendMS(nil, fmt.Sprintf("登录成功! 用户: %s", name), nil)
	infos.Mutex.Lock()
	infos.Status.Store(3)
	infos.Mutex.Unlock()
	if infos.BotClient != nil {
		go infos.startConfiguredDownloads(context.Background())
	} else {
		infos.startConfiguredDownloads(context.Background())
	}
	return nil
}

// resetStatus 断开 UserBot 连接并清理 cache, 将状态重置为未登录
func (infos *Infos) resetStatus() {
	// 1. 断开连接并清理句柄
	if infos.UserClient != nil {
		if err := infos.UserClient.Disconnect(); err != nil {
			log.Printf("UserBot 断开连接失败: %+v", err)
		}
	}
	// 2. 重置内存状态
	infos.Mutex.Lock()
	infos.UserClient = nil
	infos.Status.Store(0)
	infos.Mutex.Unlock()
}

// code 是登录回调, 暂停协程等待用户通过 Bot 发送验证码
func (infos *Infos) code() (code string, err error) {
	if infos.Status.Load() == 0 {
		infos.Mutex.Lock()
		infos.Status.Store(1)
		infos.Mutex.Unlock()
		sendMS(nil, "等待用户输入 /code 验证码...", nil, 120)
		select {
		case code := <-infos.Code:
			return code, nil
		case <-time.After(2 * time.Minute):
			err = errors.New("等待验证码超时")
			sendMS(nil, err.Error(), nil, 60)
			return "", err
		}
	} else {
		err = errors.New("当前状态不是等待验证码")
		sendMS(nil, err.Error(), nil, 60)
		return "", err
	}
	return "", nil
}

// submitCode 接收用户通过 Bot 发送的验证码并写入通道
func (infos *Infos) submitCode(str string) (err error) {
	infos.Mutex.Lock()
	defer infos.Mutex.Unlock()

	if infos.Status.Load() != 1 {
		err = errors.New("当前状态不是等待验证码")
		sendMS(nil, err.Error(), nil, 60)
		return err
	}

	// 过滤非数字字符
	var sb strings.Builder
	for _, r := range str {
		if isDigit(r) {
			sb.WriteRune(r)
		}
	}

	code := sb.String()
	infos.Code <- code
	return nil
}

// pass 是登录回调, 暂停协程等待用户通过 Bot 发送 2FA 密码
func (infos *Infos) pass() (pass string, err error) {
	if infos.Status.Load() == 1 {
		infos.Mutex.Lock()
		infos.Status.Store(2)
		infos.Mutex.Unlock()
		sendMS(nil, "等待用户输入 /pass 2FA密码...", nil, 120)
		select {
		case pass := <-infos.Pass:
			return pass, nil
		case <-time.After(2 * time.Minute):
			err = errors.New("等待2FA密码超时")
			sendMS(nil, err.Error(), nil, 60)
			return "", err
		}
	} else {
		err = errors.New("当前状态不是等待2FA密码")
		sendMS(nil, err.Error(), nil, 60)
		return "", err
	}
}

// submitPass 接收用户通过 Bot 发送的 2FA 密码并写入通道
func (infos *Infos) submitPass(pass string) (err error) {
	infos.Mutex.Lock()
	defer infos.Mutex.Unlock()

	if infos.Status.Load() != 2 {
		err = errors.New("当前状态不是等待2FA密码")
		sendMS(nil, err.Error(), nil, 60)
		return err
	}
	infos.Pass <- pass
	return nil
}

// botConf 构造 Telegram 客户端所需的通用配置
func botConf(cate string) (conf telegram.ClientConfig) {
	conf = telegram.ClientConfig{
		AppID:        infos.Conf.AppID,
		AppHash:      infos.Conf.AppHash,
		LogLevel:     telegram.LogError,
		Session:      filepath.Join(infos.FilesPath, "sessions", fmt.Sprintf("%s.session", cate)),
		Cache:        telegram.NewCache(filepath.Join(infos.FilesPath, "sessions", fmt.Sprintf("%s.cache", cate))),
		CacheSenders: true,
		DeviceConfig: telegram.DeviceConfig{
			DeviceModel:   "Android",
			SystemVersion: "Android 14",
			AppVersion:    "10.14.3",
		},
		FloodHandler: func(_ context.Context, err error) bool {
			wait := 3
			matches := infos.Rex.FindStringSubmatch(err.Error())
			if len(matches) > 1 {
				for _, match := range matches {
					if value, err := strconv.Atoi(match); err == nil {
						wait = value
						break
					}
				}
			}
			debugf("访问太过频繁: client: %s wait: %d err: %v", cate, wait+1, err)
			waitUntil := time.Now().Add(time.Duration(wait+1) * time.Second)
			infos.WaitUntil.Store(waitUntil.Unix())
			time.Sleep(time.Duration(wait+1) * time.Second)
			return true
		},
	}
	if infos.Conf.Proxy != "" {
		proxy, err := telegram.ProxyFromURL(infos.Conf.Proxy)
		if err == nil {
			conf.Proxy = proxy
		} else {
			log.Printf("代理地址解析失败: %v", err)
		}
	}
	return conf
}
