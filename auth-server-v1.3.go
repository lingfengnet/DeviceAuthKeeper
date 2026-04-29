package main

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"html"
	"log"
	"net/http"
	"os"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

const (
	VERSION = "1.3.4"
)

const (
	DB_FILE     = "licenses.db"
	CONFIG_FILE = "server_config.json"
)

type Config struct {
	Port      int    `json:"port"`
	AdminPass string `json:"admin_pass"`
}

// ExpireTime 改为 *int64 以处理 NULL 值
type LicenseInfo struct {
	OrderID    string `json:"order_id"`
	DeviceID   string `json:"device_id"`
	Status     string `json:"status"`
	CreatedAt  int64  `json:"created_at"`
	LastCheck  int64  `json:"last_check"`
	ExpireTime *int64 `json:"expire_time"` // Can be null
	Remark     string `json:"remark"`      // New field for remark
}

// 简化版请求，不包含 Token
type SimpleVerifyRequest struct {
	DeviceID string `json:"device_id"`
}

type VerifyResponse struct {
	Status  string `json:"status"`
	Message string `json:"message"`
	Expire  *int64 `json:"expire_time,omitempty"` // Optional
}

var config Config

// 用于存储已登录的会话ID (实际应用中应使用加密的安全cookie)
var loggedInSessions = make(map[string]bool)

func init() {
	loadConfig()
	log.SetOutput(os.Stdout) // 可改为文件输出
}

func loadConfig() {
	fileData, err := os.ReadFile(CONFIG_FILE)
	if err != nil {
		log.Printf("配置文件 %s 不存在，使用默认配置并创建...", CONFIG_FILE)
		config = Config{
			Port:      8080,
			AdminPass: "default_admin_password", // 提示用户修改
		}
		// 保存默认配置
		data, _ := json.MarshalIndent(config, "", "  ")
		if err := os.WriteFile(CONFIG_FILE, data, 0600); err != nil {
			log.Fatal("无法创建默认配置文件: ", err)
		}
		return
	}
	if err := json.Unmarshal(fileData, &config); err != nil {
		log.Fatal("配置文件格式错误: ", err)
	}
	if config.AdminPass == "default_admin_password" {
		log.Println("警告: 使用了默认密码，请修改配置文件!")
	}
}

func createTables(db *sql.DB) error {
	// 原始SQL语句，增加了 remark 字段
	sqlStmt := `
	CREATE TABLE IF NOT EXISTS licenses (
			order_id TEXT NOT NULL,
			device_id TEXT NOT NULL,
			status TEXT NOT NULL DEFAULT 'pending' CHECK(status IN ('pending', 'activated', 'revoked')),
			created_at INTEGER,
			last_check INTEGER,
			expire_time INTEGER,
			remark TEXT DEFAULT '',
			UNIQUE(order_id, device_id),
			PRIMARY KEY (order_id, device_id)
		);
	CREATE INDEX IF NOT EXISTS idx_status ON licenses (status);
	CREATE TABLE IF NOT EXISTS logs (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		order_id TEXT,
		device_id TEXT,
		action TEXT,
		ip_address TEXT,
		timestamp INTEGER
	);
	`
	_, err := db.Exec(sqlStmt)
	return err
}

func main() {
	db, err := sql.Open("sqlite", DB_FILE)
	if err != nil {
		log.Fatal(err)
	}
	defer db.Close()

	if err := createTables(db); err != nil {
		log.Fatal(err)
	}

	// 简化版验证接口
	http.HandleFunc("/verify_simple", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
			return
		}

		var req SimpleVerifyRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "Invalid JSON", http.StatusBadRequest)
			return
		}

		deviceID := strings.TrimSpace(req.DeviceID)
		if deviceID == "" {
			sendJSON(w, VerifyResponse{Status: "error", Message: "Device ID is required"})
			return
		}

		// 查询数据库，使用 DeviceID 作为 OrderID 进行查询
		var info LicenseInfo
		// 使用 sql.NullInt64 来处理可能的 NULL 值
		var expireTimeScanner sql.NullInt64
		var remark string
		err := db.QueryRow(`
			SELECT order_id, device_id, status, created_at, last_check, expire_time, remark
			FROM licenses 
			WHERE order_id = ?;
		`, deviceID).Scan(&info.OrderID, &info.DeviceID, &info.Status, &info.CreatedAt, &info.LastCheck, &expireTimeScanner, &remark)

		if err != nil {
			if err == sql.ErrNoRows {
				// 如果未找到记录，则创建一个新记录，将 DeviceID 同时作为 OrderID 和 DeviceID
				now := time.Now().Unix()
				_, err = db.Exec(`
					INSERT INTO licenses (order_id, device_id, status, created_at, last_check, remark) 
					VALUES (?, ?, 'pending', ?, ?, '');
				`, deviceID, deviceID, now, now)
				if err != nil {
					log.Printf("Failed to create new license record: %v", err)
					http.Error(w, "Internal Server Error", http.StatusInternalServerError)
					return
				}
				sendJSON(w, VerifyResponse{Status: "pending", Message: "New device registered, awaiting approval."})
				log.Printf("新设备注册: %s (作为订单号)", deviceID)
				return
			} else {
				log.Printf("Database query error: %v", err)
				http.Error(w, "Internal Server Error", http.StatusInternalServerError)
				return
			}
		}

		// 将 sql.NullInt64 转换为 *int64
		var expireTimePtr *int64
		if expireTimeScanner.Valid {
			expireTimePtr = &expireTimeScanner.Int64
		}
		info.ExpireTime = expireTimePtr
		info.Remark = remark

		// 更新最后检查时间
		db.Exec("UPDATE licenses SET last_check = ? WHERE order_id = ?", time.Now().Unix(), info.OrderID)

		// 返回查询到的状态
		response := VerifyResponse{
			Status:  info.Status,
			Message: getStatusMessage(info.Status),
			Expire:  info.ExpireTime, // Now correctly handles nil
		}

		// Log the action
		logAction(db, info.OrderID, info.DeviceID, "verify", getClientIP(r))

		sendJSON(w, response)
	})

	// Shutdown notification handler
	http.HandleFunc("/shutdown_notify", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
			return
		}

		var req struct {
			DeviceID string `json:"device_id"`
			Action   string `json:"action"`
		}

		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "Invalid JSON", http.StatusBadRequest)
			return
		}

		deviceID := strings.TrimSpace(req.DeviceID)
		if deviceID == "" {
			sendJSON(w, map[string]string{"status": "error", "message": "Device ID is required"})
			return
		}

		// 记录操作日志
		logAction(db, deviceID, deviceID, "shutdown", getClientIP(r))

		sendJSON(w, map[string]string{"status": "success", "message": "Shutdown notification received"})
		log.Printf("设备 %s 已执行关机", deviceID)
	})

	// Admin routes
	http.HandleFunc("/admin", adminPage)
	http.HandleFunc("/list", listLicenses)
	http.HandleFunc("/update_remark", updateRemarkHandler) // New handler for updating remarks
	http.HandleFunc("/activate", func(w http.ResponseWriter, r *http.Request) { handleActivationRevocation(w, r, "activated", db) })
	http.HandleFunc("/revoke", func(w http.ResponseWriter, r *http.Request) { handleActivationRevocation(w, r, "revoked", db) })
	http.HandleFunc("/delete", func(w http.ResponseWriter, r *http.Request) { handleDelete(w, r, db) })
	http.HandleFunc("/logout", logoutHandler)

	// Listen on all network interfaces (修复点: 0.0.0.0)
	bindAddr := fmt.Sprintf("0.0.0.0:%d", config.Port)
	log.Printf("授权服务器 V%s (增强版) 启动中... 监听地址: %s (内网访问: http://<YOUR_SERVER_IP>:%d)", VERSION, bindAddr, config.Port)
	log.Fatal(http.ListenAndServe(bindAddr, nil))
}

// sendJSON is a helper function to send JSON responses
func sendJSON(w http.ResponseWriter, v interface{}) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(v)
}

func getStatusMessage(status string) string {
	messages := map[string]string{
		"pending":   "授权待审核",
		"activated": "授权已激活",
		"revoked":   "授权已撤销",
	}
	if msg, ok := messages[status]; ok {
		return msg
	}
	return "未知状态"
}

// Admin page handler with session management and styling
func adminPage(w http.ResponseWriter, r *http.Request) {
	// 检查会话Cookie
	sessionID, err := r.Cookie("admin_session")
	if err == nil && loggedInSessions[sessionID.Value] {
		// 如果有有效的会话，直接跳转到列表页
		listLicenses(w, r)
		return
	}

	if r.Method != http.MethodPost {
		// 显示带样式的登录页面
		fmt.Fprintf(w, `
<!DOCTYPE html>
<html lang="zh-CN">
<head>
    <meta charset="UTF-8">
    <meta name="viewport" content="width=device-width, initial-scale=1.0">
    <title>授权系统 - 登录</title>
    <style>
        body { font-family: Arial, sans-serif; background-color: #f0f2f5; display: flex; justify-content: center; align-items: center; height: 100vh; margin: 0; }
        .login-container { background-color: white; padding: 2rem; border-radius: 8px; box-shadow: 0 2px 10px rgba(0,0,0,0.1); width: 100%%; max-width: 400px; }
        h2 { text-align: center; color: #333; margin-bottom: 1.5rem; }
        input[type="password"] { width: 100%%; padding: 0.75rem; margin-bottom: 1rem; border: 1px solid #ccc; border-radius: 4px; box-sizing: border-box; }
        button { width: 100%%; padding: 0.75rem; background-color: #007bff; color: white; border: none; border-radius: 4px; cursor: pointer; font-size: 1rem; }
        button:hover { background-color: #0056b3; }
    </style>
</head>
<body>
    <div class="login-container">
        <h2>管理员登录</h2>
        <form method="POST">
            <input type="password" name="password" placeholder="请输入管理员密码" required>
            <button type="submit">登录</button>
        </form>
    </div>
</body>
</html>
`)
		return
	}

	// 处理登录请求
	r.ParseForm()
	if r.FormValue("password") != config.AdminPass {
		http.Error(w, "密码错误", http.StatusUnauthorized)
		return
	}

	// 登录成功，创建一个会话ID
	newSessionID := fmt.Sprintf("%d", time.Now().UnixNano()) // 简单生成一个ID
	loggedInSessions[newSessionID] = true

	// 设置Cookie
	http.SetCookie(w, &http.Cookie{
		Name:  "admin_session",
		Value: newSessionID,
		Path:  "/",
	})

	// 重定向到列表页
	http.Redirect(w, r, "/list", http.StatusSeeOther)
}

func listLicenses(w http.ResponseWriter, r *http.Request) {
	db, err := sql.Open("sqlite", DB_FILE)
	if err != nil {
		http.Error(w, "Server Error", http.StatusInternalServerError)
		return
	}
	defer db.Close()

	rows, err := db.Query("SELECT order_id, device_id, status, created_at, last_check, expire_time, remark FROM licenses ORDER BY created_at DESC")
	if err != nil {
		http.Error(w, "Server Error", http.StatusInternalServerError)
		return
	}
	defer rows.Close()

	var licenses []LicenseInfo
	for rows.Next() {
		var l LicenseInfo
		var expireTimeScanner sql.NullInt64 // Handle NULL for expire_time
		err := rows.Scan(&l.OrderID, &l.DeviceID, &l.Status, &l.CreatedAt, &l.LastCheck, &expireTimeScanner, &l.Remark)
		if err != nil {
			continue
		}
		// Convert sql.NullInt64 to *int64
		if expireTimeScanner.Valid {
			l.ExpireTime = &expireTimeScanner.Int64
		} else {
			l.ExpireTime = nil
		}
		licenses = append(licenses, l)
	}

	// 带样式的列表页面，增加了备注和在线状态列
	fmt.Fprintf(w, `
<!DOCTYPE html>
<html lang="zh-CN">
<head>
    <meta charset="UTF-8">
    <meta name="viewport" content="width=device-width, initial-scale=1.0">
    <title>授权管理系统</title>
    <style>
        body { font-family: 'Segoe UI', Tahoma, Geneva, Verdana, sans-serif; background-color: #f8f9fa; margin: 0; padding: 20px; color: #333; }
        .container { max-width: 1200px; margin: 0 auto; background: white; padding: 2rem; border-radius: 8px; box-shadow: 0 0 10px rgba(0,0,0,0.05); }
        h2 { color: #2c3e50; border-bottom: 2px solid #eee; padding-bottom: 10px; }
        .controls { margin-bottom: 20px; }
        .btn-refresh { background-color: #28a745; color: white; padding: 0.5rem 1rem; text-decoration: none; border-radius: 4px; }
        .btn-refresh:hover { background-color: #218838; }
        table { width: 100%%; border-collapse: collapse; margin-top: 1rem; table-layout: fixed; }
        th, td { padding: 12px 15px; text-align: left; border-bottom: 1px solid #ddd; }
        th:last-child, td:last-child { width: 150px; min-width: 150px; }
        th { background-color: #f1f1f1; font-weight: bold; color: #555; }
        tr:nth-child(even) { background-color: #f9f9f9; }
        tr:hover { background-color: #f5f5f5; }
        .status-pending { color: #ffc107; font-weight: bold; }
        .status-activated { color: #28a745; font-weight: bold; }
        .status-revoked { color: #dc3545; font-weight: bold; }
        .online-status { font-weight: bold; }
        .online { color: #28a745; }
        .offline { color: #6c757d; }
        .action-buttons { display: flex; flex-direction: column; gap: 0.5rem; }
        .action-buttons a, .action-buttons button { text-decoration: none; display: block; width: 100%; }
        .btn-action { padding: 0.35rem 0.7rem; border-radius: 3px; color: white; text-align: center; font-size: 0.9em; width: 100%; box-sizing: border-box; }
        .btn-activate { background-color: #28a745; }
        .btn-activate:hover { background-color: #218838; }
        .btn-revoke { background-color: #dc3545; }
        .btn-revoke:hover { background-color: #c82333; }
        .btn-edit-remark { background-color: #007bff; }
        .btn-edit-remark:hover { background-color: #0056b3; }
        .btn-delete { background-color: #6c757d; }
        .btn-delete:hover { background-color: #5a6268; }
        .btn-logout { background-color: #6c757d; padding: 0.5rem 1rem; text-decoration: none; border-radius: 4px; color: white; display: inline-block; margin-top: 1rem; }
        .btn-logout:hover { background-color: #5a6268; }
        .modal { display: none; position: fixed; z-index: 1; left: 0; top: 0; width: 100%%; height: 100%%; overflow: auto; background-color: rgba(0,0,0,0.4); }
        .modal-content { background-color: #fefefe; margin: 15%% auto; padding: 20px; border: 1px solid #888; border-radius: 8px; width: 80%%; max-width: 400px; }
        .close { color: #aaa; float: right; font-size: 28px; font-weight: bold; cursor: pointer; }
        .close:hover { color: black; }
        textarea.remark-input { width: 100%%; padding: 10px; box-sizing: border-box; resize: vertical; min-height: 80px; }
        .save-remark-btn { background-color: #007bff; color: white; padding: 0.5rem 1rem; border: none; border-radius: 4px; cursor: pointer; margin-top: 10px; }
        .save-remark-btn:hover { background-color: #0056b3; }
    </style>
</head>
<body>
    <div class="container">
        <h2>授权许可证列表 <span style="font-size: 0.6em; color: #666;">v` + VERSION + `</span></h2>
        <div class="controls">
            <a href="/list" class="btn-refresh">🔄 刷新列表</a>
        </div>
        <table>
            <thead>
                <tr>
                    <th>订单号 (设备ID)</th>
                    <th>设备ID</th>
                    <th>备注</th>
                    <th>状态</th>
                    <th>创建时间</th>
                    <th>最后检查</th>
                    <th>在线状态</th>
                    <th>到期时间</th>
                    <th>操作</th>
                </tr>
            </thead>
            <tbody>
`)
	for _, l := range licenses {
		createdAtStr := time.Unix(l.CreatedAt, 0).Format("2006-01-02 15:04:05")
		lastCheckStr := time.Unix(l.LastCheck, 0).Format("2006-01-02 15:04:05")

		// --- 新增：计算在线状态 ---
		onlineStatusText := "离线"
		onlineStatusClass := "offline"
		
		// 检查是否有关机记录
		var shutdownCount int
		err := db.QueryRow("SELECT COUNT(*) FROM logs WHERE order_id = ? AND action = 'shutdown'", l.OrderID).Scan(&shutdownCount)
		if err == nil && shutdownCount > 0 {
			// 如果有关机记录，显示已执行关机
			onlineStatusText = "已执行关机"
			onlineStatusClass = "offline"
		} else {
			// 否则根据最后检查时间判断在线状态
			lastCheckTime := time.Unix(l.LastCheck, 0)
			isOnline := time.Since(lastCheckTime).Minutes() < 5 // 5分钟内视为在线
			if isOnline {
				onlineStatusText = "在线"
				onlineStatusClass = "online"
			}
		}
		// -------------------------

		expireStr := "永久"
		if l.ExpireTime != nil { // Check for nil before dereferencing
			expireStr = time.Unix(*l.ExpireTime, 0).Format("2006-01-02 15:04:05")
		}

		// 为不同状态添加CSS类
		statusClass := ""
		switch l.Status {
		case "pending":
			statusClass = "status-pending"
		case "activated":
			statusClass = "status-activated"
		case "revoked":
			statusClass = "status-revoked"
		}

		// 为简化，将 OrderID 作为操作的目标
		fmt.Fprintf(w, `<tr>
			<td>%s</td>
			<td>%s</td>
			<td id="remark-%s">%s</td>
			<td class="%s">%s</td>
			<td>%s</td>
			<td>%s</td>
			<td><span class="online-status %s">%s</span></td>
			<td>%s</td>
			<td class="action-buttons">
				<button onclick="openRemarkModal('%s', '%s')" class='btn-action btn-edit-remark'>编辑备注</button>
				<a href='/activate?order_id=%s' class='btn-action btn-activate'>激活</a>
				<a href='/revoke?order_id=%s' class='btn-action btn-revoke'>撤销</a>
				<a href='/delete?order_id=%s' class='btn-action btn-delete' onclick="return confirm('确定要删除此授权吗？');">删除</a>
			</td>
		</tr>`,
			html.EscapeString(l.OrderID), html.EscapeString(l.DeviceID),
			html.EscapeString(l.OrderID), html.EscapeString(l.Remark), // Remark cell
			statusClass, html.EscapeString(l.Status),
			createdAtStr, lastCheckStr,
			onlineStatusClass, onlineStatusText, // Online status cell
			expireStr,
			l.OrderID, html.EscapeString(l.Remark), // Button args for modal
			l.OrderID, l.OrderID, l.OrderID)
	}
	fmt.Fprintf(w, `
            </tbody>
        </table>
        <br>
        <a href="/logout" class="btn-logout">退出登录</a>
    </div>

    <!-- 备注编辑模态框 -->
    <div id="remarkModal" class="modal">
        <div class="modal-content">
            <span class="close">&times;</span>
            <h3>编辑备注</h3>
            <textarea id="remarkInput" class="remark-input" placeholder="请输入备注..."></textarea>
            <button id="saveRemarkBtn" class="save-remark-btn">保存</button>
        </div>
    </div>

    <script>
        var modal = document.getElementById('remarkModal');
        var span = document.getElementsByClassName("close")[0];
        var saveBtn = document.getElementById("saveRemarkBtn");
        var currentOrderId;

        function openRemarkModal(orderId, currentRemark) {
            currentOrderId = orderId;
            document.getElementById("remarkInput").value = currentRemark || '';
            modal.style.display = "block";
        }

        span.onclick = function() { modal.style.display = "none"; }
        window.onclick = function(event) {
            if (event.target == modal) { modal.style.display = "none"; }
        }

        saveBtn.onclick = function() {
            var newRemark = document.getElementById("remarkInput").value;
            fetch('/update_remark', {
                method: 'POST',
                headers: {'Content-Type': 'application/x-www-form-urlencoded'},
                body: 'order_id=' + encodeURIComponent(currentOrderId) + '&remark=' + encodeURIComponent(newRemark)
            }).then(response => {
                if (response.ok) {
                    document.getElementById('remark-' + currentOrderId).textContent = newRemark;
                    modal.style.display = "none";
                } else {
                    alert('更新失败');
                }
            });
        }
    </script>
</body>
</html>
`)
}

// New handler to update the remark
func updateRemarkHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
		return
	}

	orderID := r.FormValue("order_id")
	newRemark := r.FormValue("remark")

	if orderID == "" {
		http.Error(w, "Missing order ID", http.StatusBadRequest)
		return
	}

	db, err := sql.Open("sqlite", DB_FILE)
	if err != nil {
		http.Error(w, "Server Error", http.StatusInternalServerError)
		return
	}
	defer db.Close()

	stmt, err := db.Prepare("UPDATE licenses SET remark = ? WHERE order_id = ?")
	if err != nil {
		http.Error(w, "Server Error", http.StatusInternalServerError)
		return
	}
	defer stmt.Close()

	_, err = stmt.Exec(newRemark, orderID)
	if err != nil {
		http.Error(w, "Server Error", http.StatusInternalServerError)
		return
	}

	// Redirect back to list page after successful update
	http.Redirect(w, r, "/list", http.StatusSeeOther)
}

func handleActivationRevocation(w http.ResponseWriter, r *http.Request, newStatus string, db *sql.DB) {
	orderID := r.URL.Query().Get("order_id")
	if orderID == "" {
		http.Error(w, "Missing order ID", http.StatusBadRequest)
		return
	}

	stmt, err := db.Prepare("UPDATE licenses SET status = ? WHERE order_id = ?")
	if err != nil {
		http.Error(w, "Server Error", http.StatusInternalServerError)
		return
	}
	defer stmt.Close()

	_, err = stmt.Exec(newStatus, orderID)
	if err != nil {
		http.Error(w, "Server Error", http.StatusInternalServerError)
		return
	}

	logAction(db, orderID, "", "change_status_"+strings.ToLower(newStatus), getClientIP(r))
	http.Redirect(w, r, "/list", http.StatusSeeOther)
}

func handleDelete(w http.ResponseWriter, r *http.Request, db *sql.DB) {
	orderID := r.URL.Query().Get("order_id")
	if orderID == "" {
		http.Error(w, "Missing order ID", http.StatusBadRequest)
		return
	}

	// 开始事务
	tx, err := db.Begin()
	if err != nil {
		http.Error(w, "Server Error", http.StatusInternalServerError)
		return
	}

	// 删除相关的日志记录
	_, err = tx.Exec("DELETE FROM logs WHERE order_id = ?", orderID)
	if err != nil {
		tx.Rollback()
		http.Error(w, "Server Error", http.StatusInternalServerError)
		return
	}

	// 删除授权记录
	_, err = tx.Exec("DELETE FROM licenses WHERE order_id = ?", orderID)
	if err != nil {
		tx.Rollback()
		http.Error(w, "Server Error", http.StatusInternalServerError)
		return
	}

	// 提交事务
	if err := tx.Commit(); err != nil {
		http.Error(w, "Server Error", http.StatusInternalServerError)
		return
	}

	logAction(db, orderID, "", "delete_license", getClientIP(r))
	http.Redirect(w, r, "/list", http.StatusSeeOther)
}

func logoutHandler(w http.ResponseWriter, r *http.Request) {
	// 获取并删除会话
	sessionID, err := r.Cookie("admin_session")
	if err == nil {
		delete(loggedInSessions, sessionID.Value)
	}
	// 删除Cookie
	http.SetCookie(w, &http.Cookie{
		Name:   "admin_session",
		Value:  "",
		Path:   "/",
		MaxAge: -1,
	})
	// 重定向到登录页
	http.Redirect(w, r, "/admin", http.StatusSeeOther)
}

func logAction(db *sql.DB, orderID, deviceID, action, ip string) {
	db.Exec("INSERT INTO logs (order_id, device_id, action, ip_address, timestamp) VALUES (?, ?, ?, ?, ?)",
		orderID, deviceID, action, ip, time.Now().Unix())
}

func getClientIP(r *http.Request) string {
	// Get IP from X-Forwarded-For header or RemoteAddr
	forwarded := r.Header.Get("X-Forwarded-For")
	if forwarded != "" {
		return strings.Split(forwarded, ", ")[0]
	}
	return r.RemoteAddr
}
