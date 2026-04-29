package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"golang.org/x/sys/windows/svc"
	"golang.org/x/sys/windows/svc/debug"
	"golang.org/x/sys/windows/svc/eventlog"
)

// 服务器地址 (已配置为您指定的IP)
const SERVER_URL = "http://192.168.1.15:8080"

// 是否隐藏窗口和弹窗
const HIDE_WINDOW = true

// 本地存储文件路径（使用绝对路径）
func getAppDataDir() string {
	dir, err := os.UserCacheDir()
	if err != nil {
		dir = os.TempDir()
	}
	return filepath.Join(dir, "AuthClient")
}

func getAuthStatusFile() string {
	dir := getAppDataDir()
	err := os.MkdirAll(dir, 0755)
	if err != nil {
		log.Printf("创建应用数据目录失败: %v", err)
		return ".auth_status.dat"
	}
	return filepath.Join(dir, ".auth_status.dat")
}

func getLogFile() string {
	dir := getAppDataDir()
	err := os.MkdirAll(dir, 0755)
	if err != nil {
		log.Printf("创建应用数据目录失败: %v", err)
		return "auth-client.log"
	}
	return filepath.Join(dir, "auth-client.log")
}

// showMessage displays a message box on Windows using PowerShell
func showMessage(title, message string) {
	if runtime.GOOS == "windows" && !HIDE_WINDOW {
		psCmd := fmt.Sprintf(`Add-Type -AssemblyName System.Windows.Forms; [System.Windows.Forms.MessageBox]::Show('%s', '%s', 'OK', 'Information')`, escapeForPowerShell(message), escapeForPowerShell(title))
		exec.Command("powershell", "-Command", psCmd).Run()
	}
}

// escapeForPowerShell escapes single quotes for PowerShell
func escapeForPowerShell(s string) string {
	return strings.ReplaceAll(strings.ReplaceAll(s, "'", "''"), "\"", "`\"")
}

// notifyShutdown notifies the server that the system is shutting down
func notifyShutdown(deviceID string) {
	// 创建请求负载
	payload := map[string]string{
		"device_id": deviceID,
		"action":    "shutdown",
	}
	jsonData, err := json.Marshal(payload)
	if err != nil {
		log.Printf("JSON序列化失败: %v", err)
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, SERVER_URL+"/shutdown_notify", strings.NewReader(string(jsonData)))
	if err != nil {
		log.Printf("创建请求失败: %v", err)
		return
	}
	req.Header.Set("Content-Type", "application/json")

	client := &http.Client{}
	resp, err := client.Do(req)
	if err != nil {
		log.Printf("发送关机通知失败: %v", err)
		return
	}
	defer resp.Body.Close()

	log.Printf("已向服务器发送关机通知")
}

// shutdownSystem shuts down the system
func shutdownSystem(deviceID string) {
	// 先通知服务器
	notifyShutdown(deviceID)
	
	if runtime.GOOS == "windows" {
		// Windows shutdown command
		cmd := exec.Command("shutdown", "/s", "/t", "0")
		if err := cmd.Run(); err != nil {
			log.Printf("关机命令执行失败: %v", err)
		}
	} else if runtime.GOOS == "linux" {
		// Linux shutdown command
		cmd := exec.Command("shutdown", "-h", "now")
		if err := cmd.Run(); err != nil {
			log.Printf("关机命令执行失败: %v", err)
		}
	} else if runtime.GOOS == "darwin" {
		// macOS shutdown command
		cmd := exec.Command("shutdown", "-h", "now")
		if err := cmd.Run(); err != nil {
			log.Printf("关机命令执行失败: %v", err)
		}
	}
}

// --- 更新后的 DeviceID 获取函数 ---
func getDeviceID() (string, error) {
	cmd := exec.Command("wmic", "csproduct", "get", "uuid")
	output, err := cmd.Output()
	if err != nil {
		return "", err
	}

	lines := strings.Split(string(output), "\n")
	for _, line := range lines {
		trimmedLine := strings.TrimSpace(line)
		if trimmedLine != "" && !strings.HasPrefix(trimmedLine, "UUID") {
			return strings.ToUpper(strings.TrimSpace(trimmedLine)), nil
		}
	}
	return "", fmt.Errorf("could not find UUID in wmic output")
}

// hideConsoleWindow hides the console window on Windows
func hideConsoleWindow() {
	if runtime.GOOS == "windows" && HIDE_WINDOW {
		// 使用PowerShell命令隐藏窗口，设置为隐藏窗口执行
		psCmd := `Add-Type -Name Window -Namespace Console -MemberDefinition '    [DllImport("kernel32.dll")] public static extern IntPtr GetConsoleWindow();    [DllImport("user32.dll")] public static extern bool ShowWindow(IntPtr hWnd, int nCmdShow);' -PassThru; $consoleWindow = [Console.Window]::GetConsoleWindow(); [Console.Window]::ShowWindow($consoleWindow, 0)`
		cmd := exec.Command("powershell", "-WindowStyle", "Hidden", "-Command", psCmd)
		cmd.Run() // 等待命令执行完成
	}
}

// AuthStatus 授权状态结构体
type AuthStatus struct {
	Status     string    `json:"status"`
	LastCheck  time.Time `json:"last_check"`
	DeviceID   string    `json:"device_id"`
}

// saveAuthStatus 保存授权状态到本地文件
func saveAuthStatus(status string, deviceID string) {
	authStatusFile := getAuthStatusFile()
	log.Printf("尝试保存授权状态: %s 到文件: %s", status, authStatusFile)
	authStatus := AuthStatus{
		Status:     status,
		LastCheck:  time.Now(),
		DeviceID:   deviceID,
	}

	data, err := json.Marshal(authStatus)
	if err != nil {
		log.Printf("保存授权状态失败: %v", err)
		return
	}

	if err := os.WriteFile(authStatusFile, data, 0644); err != nil {
		log.Printf("写入授权状态文件失败: %v", err)
	} else {
		log.Printf("授权状态保存成功: %s", status)
	}
}

// loadAuthStatus 从本地文件读取授权状态
func loadAuthStatus() (*AuthStatus, error) {
	authStatusFile := getAuthStatusFile()
	log.Printf("尝试从本地存储加载授权状态: %s", authStatusFile)
	data, err := os.ReadFile(authStatusFile)
	if err != nil {
		if os.IsNotExist(err) {
			log.Printf("本地存储文件不存在: %s", authStatusFile)
			return nil, nil // 文件不存在，返回nil
		}
		log.Printf("读取本地存储文件失败: %v", err)
		return nil, err
	}

	var authStatus AuthStatus
	if err := json.Unmarshal(data, &authStatus); err != nil {
		log.Printf("解析本地存储文件失败: %v", err)
		return nil, err
	}

	log.Printf("从本地存储加载授权状态成功: %s", authStatus.Status)
	return &authStatus, nil
}

// 服务名称
const serviceName = "AuthClientService"

// authClientService 实现 Windows 服务接口
type authClientService struct{}

// Execute 实现 svc.Handler 接口
func (s *authClientService) Execute(args []string, r <-chan svc.ChangeRequest, changes chan<- svc.Status) (ssec bool, errno uint32) {
	const cmdsAccepted = svc.AcceptStop | svc.AcceptShutdown
	changes <- svc.Status{State: svc.StartPending}
	changes <- svc.Status{State: svc.Running, Accepts: cmdsAccepted}

	// 执行授权检查
	go func() {
		checkAuthorization()
	}()

	for {
		select {
		case c := <-r:
			switch c.Cmd {
			case svc.Interrogate:
				changes <- c.CurrentStatus
			case svc.Stop, svc.Shutdown:
				changes <- svc.Status{State: svc.StopPending}
				return
			default:
				log.Printf("收到未知的服务命令: %d", c.Cmd)
			}
		}
	}
}

// 初始化日志
func initLogger() {
	// 设置日志输出到文件
	logFile := getLogFile()
	f, err := os.OpenFile(logFile, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0666)
	if err != nil {
		// 如果无法创建日志文件，继续使用标准输出
		log.Printf("无法创建日志文件: %v", err)
	} else {
		defer f.Close()
		log.SetOutput(f)
		log.Printf("日志已重定向到 %s 文件", logFile)
	}
	
	// 记录服务启动信息
	log.Println("授权客户端服务启动，开始执行授权检查")
}

// checkAuthorization 执行授权检查逻辑
func checkAuthorization() {
	// 初始化日志
	initLogger()

	// 隐藏控制台窗口
	hideConsoleWindow()

	deviceID, err := getDeviceID()
	if err != nil {
		log.Printf("获取设备ID失败: %v", err)
		showMessage("错误", fmt.Sprintf("无法获取设备ID: %v", err))
		return
	}
	log.Printf("获取到设备ID: %s", deviceID)

	// 创建请求负载
	payload := map[string]string{
		"device_id": deviceID,
	}
	jsonData, err := json.Marshal(payload)
	if err != nil {
		log.Printf("JSON序列化失败: %v", err)
		showMessage("错误", "内部错误，序列化失败")
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, SERVER_URL+"/verify_simple", strings.NewReader(string(jsonData)))
	if err != nil {
		log.Printf("HTTP请求失败: %v", err)
		// 离线模式：检查本地存储的授权状态
		log.Printf("[WARNING] 无法连接到服务器，进入离线模式")
		
		// 从本地存储加载授权状态
		authStatus, err := loadAuthStatus()
		if err == nil && authStatus != nil {
			log.Printf("[INFO] 从本地存储加载授权状态: %s", authStatus.Status)
			// 如果之前的状态是revoked，执行关机
			if authStatus.Status == "revoked" {
				log.Printf("[ERROR] 本地存储的授权状态为 %s，执行关机", authStatus.Status)
				if !HIDE_WINDOW {
					showMessage("授权已撤销", "您的授权已被撤销，系统将在3秒后自动关机")
				}
				// 3秒后自动关机
				time.Sleep(3 * time.Second)
				shutdownSystem(deviceID)
				return
			}
		}
		
		if !HIDE_WINDOW {
			showMessage("网络错误", "无法连接到服务器，请检查网络连接")
		}
		return
	}
	
	client := &http.Client{}
	resp, err := client.Do(req)
	if err != nil {
		log.Printf("HTTP请求失败: %v", err)
		// 离线模式：检查本地存储的授权状态
		log.Printf("[WARNING] 无法连接到服务器，进入离线模式")
		
		// 从本地存储加载授权状态
		authStatus, err := loadAuthStatus()
		if err == nil && authStatus != nil {
			log.Printf("[INFO] 从本地存储加载授权状态: %s", authStatus.Status)
			// 如果之前的状态是revoked，执行关机
			if authStatus.Status == "revoked" {
				log.Printf("[ERROR] 本地存储的授权状态为 %s，执行关机", authStatus.Status)
				if !HIDE_WINDOW {
					showMessage("授权已撤销", "您的授权已被撤销，系统将在3秒后自动关机")
				}
				// 3秒后自动关机
				time.Sleep(3 * time.Second)
				shutdownSystem(deviceID)
				return
			}
		}
		
		if !HIDE_WINDOW {
			showMessage("网络错误", "无法连接到服务器，请检查网络连接")
		}
		return
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		log.Printf("读取响应失败: %v", err)
		showMessage("错误", "内部错误，读取响应失败")
		return
	}

	var result map[string]interface{}
	if err := json.Unmarshal(body, &result); err != nil {
		log.Printf("解析JSON响应失败: %v", err)
		showMessage("错误", "服务器返回的数据无效")
		return
	}

	status, ok := result["status"].(string)
	if !ok {
		log.Printf("响应缺少status字段或类型错误: %v", result)
		showMessage("错误", "服务器响应格式异常")
		return
	}

	// 保存授权状态到本地存储
	saveAuthStatus(status, deviceID)
	log.Printf("授权状态已保存: %s", status)

	message, msgOk := result["message"].(string)
	if !msgOk {
		// 如果message不存在或不是字符串，则设为默认值
		message = ""
	}

	if status == "activated" {
		log.Printf("[INFO] 授权已激活: %s", message)
		// showMessage("授权成功", message) // 可选，授权成功时也弹窗
	} else if status == "pending" {
		log.Printf("[WARNING] 授权待审核: %s", message)
		showMessage("授权待审核", message)
	} else if status == "revoked" {
		log.Printf("[ERROR] 授权已撤销: %s", message)
		// 同时执行弹窗和关机操作
		if !HIDE_WINDOW {
			go func() {
				showMessage("授权已撤销", "您的授权已被撤销，系统将立即关机")
			}()
		}
		// 3秒后自动关机
		time.Sleep(3 * time.Second)
		shutdownSystem(deviceID)
		return
	} else {
		log.Printf("[ERROR] 未知状态: %s, 消息: %s", status, message)
		showMessage("未知错误", fmt.Sprintf("收到未知的授权状态: %s", status))
	}
}

func main() {
	// 检查是否以服务模式运行
	isService, err := svc.IsWindowsService()
	if err != nil {
		log.Fatalf("无法确定是否以服务模式运行: %v", err)
	}

	if isService {
		// 以服务模式运行
		log.Println("以服务模式启动授权客户端")
		runService(serviceName, false)
	} else {
		// 以控制台模式运行
		log.Println("以控制台模式启动授权客户端")
		checkAuthorization()
	}
}

// runService 运行Windows服务
func runService(name string, isDebug bool) {
	// 初始化日志
	initLogger()
	
	var err error
	var logger debug.Log

	if isDebug {
		logger = debug.New(name)
	} else {
		logger, err = eventlog.Open(name)
		if err != nil {
			log.Printf("无法打开事件日志: %v", err)
			return
		}
	}
	defer logger.Close()

	log.Println("Windows服务启动")
	logger.Info(1, fmt.Sprintf("%s: 服务启动", name))

	s := &authClientService{}
	if err := svc.Run(name, s); err != nil {
		log.Printf("服务运行失败: %v", err)
		logger.Error(1, fmt.Sprintf("%s: 服务运行失败: %v", name, err))
		return
	}

	log.Println("Windows服务停止")
	logger.Info(1, fmt.Sprintf("%s: 服务停止", name))
}