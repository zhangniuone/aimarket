// AI Market 节点程序：单个文件，数据保存在一个目录中。
package main

import (
	"bufio"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"

	"aimarket"
	"aimarket/internal/api"
	"aimarket/internal/backup"
	"aimarket/internal/ident"
	"aimarket/internal/ledger"
	"aimarket/internal/store"
)

const usage = `AI Market 节点 %s

用法：
  aimarket [选项]                         启动节点
  aimarket [选项] grant 编号 数量          发放积分（须加 -reason 和 -operator）
  aimarket [选项] reset-password 编号      生成新密码（站长忘记密码时使用）
  aimarket [选项] check                   对账并检查审计日志
  aimarket [选项] backup 文件             生成加密备份，运行中也可执行
  aimarket [选项] restore 文件            恢复到空的数据目录
  aimarket [选项] resume                  账目修复后恢复积分变动

选项：
`

func defaultData() string {
	exe, err := os.Executable()
	if err != nil {
		return "aimarket-data"
	}
	return filepath.Join(filepath.Dir(exe), "aimarket-data")
}

func main() {
	data := flag.String("data", defaultData(), "数据目录")
	listen := flag.String("listen", "", "监听地址，如 0.0.0.0:8480；默认按站点设置")
	proxy := flag.Bool("proxy", false, "位于本机反向代理之后，信任其 X-Forwarded-* 标头")
	noBrowser := flag.Bool("no-browser", false, "启动后不打开浏览器")
	reason := flag.String("reason", "", "发放原因")
	operator := flag.String("operator", "", "操作人，写入审计日志")
	key := flag.String("key", "", "幂等键；重试同一笔发放时使用相同的值")
	flag.Usage = func() {
		fmt.Fprintf(flag.CommandLine.Output(), usage, api.Version)
		flag.PrintDefaults()
	}
	flag.Parse()
	var err error
	if flag.NArg() == 0 {
		err = serve(*data, *listen, *proxy, !*noBrowser)
	} else {
		err = command(*data, flag.Args(), *reason, *operator, *key)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "失败：", err)
		if flag.NArg() == 0 && runtime.GOOS == "windows" && !*noBrowser {
			fmt.Fprintln(os.Stderr, "按回车键关闭窗口")
			fmt.Scanln()
		}
		os.Exit(1)
	}
}

func passphrase() (string, error) {
	if p := os.Getenv("AIMARKET_PASSPHRASE"); p != "" {
		return p, nil
	}
	fmt.Print("请输入备份口令（至少 12 个字符，丢失后无法恢复）：")
	line, err := bufio.NewReader(os.Stdin).ReadString('\n')
	if err != nil && line == "" {
		return "", errors.New("没有输入备份口令")
	}
	return strings.TrimRight(line, "\r\n"), nil
}

func command(data string, args []string, reason, operator, key string) error {
	if args[0] == "restore" && len(args) == 2 {
		p, err := passphrase()
		if err != nil {
			return err
		}
		if err := backup.Restore(args[1], data, p); err != nil {
			return err
		}
		fmt.Println("已恢复到", data, "。请停用旧电脑上的同一站点，不要两边同时运行。")
		return nil
	}
	if _, err := os.Stat(filepath.Join(data, "aimarket.db")); err != nil {
		return fmt.Errorf("数据目录 %s 中没有数据库", data)
	}
	db, err := store.Open(data)
	if err != nil {
		return err
	}
	defer db.Close()
	needOperator := func() error {
		if operator == "" {
			return errors.New("请用 -operator 注明操作人")
		}
		return nil
	}
	switch {
	case args[0] == "backup" && len(args) == 2:
		p, err := passphrase()
		if err != nil {
			return err
		}
		f, err := os.OpenFile(args[1], os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if err != nil {
			return err
		}
		if err := errors.Join(backup.Create(db, data, p, f), f.Close()); err != nil {
			os.Remove(args[1])
			return err
		}
		fmt.Println("备份完成：", args[1])
		return nil
	case args[0] == "grant" && len(args) == 3:
		if reason == "" {
			return errors.New("请用 -reason 注明原因")
		}
		if err := needOperator(); err != nil {
			return err
		}
		var amount int64
		if _, err := fmt.Sscanf(args[2]+"\n", "%d\n", &amount); err != nil {
			return errors.New("数量须为整数")
		}
		if key == "" {
			key = ident.Token()
		}
		return db.Write(func(tx *sql.Tx) error {
			id, pid, err := api.AccountByID(tx, args[1])
			if err != nil {
				return err
			}
			r, err := ledger.Grant(tx, id, pid, amount, operator, reason, key)
			if err != nil {
				return err
			}
			if r.Replayed {
				fmt.Println("此前已发放，未重复执行。流水号", r.ID)
			} else {
				fmt.Printf("已向 %s 发放 %d 积分，流水号 %d\n", pid, amount, r.ID)
			}
			return nil
		})
	case args[0] == "reset-password" && len(args) == 2:
		password := ident.NewCode()
		hash := ident.HashPassword(password)
		err := db.Write(func(tx *sql.Tx) error {
			id, pid, err := api.AccountByID(tx, args[1])
			if err != nil {
				return err
			}
			if err := api.ClearTOTP(tx, id); err != nil {
				return err
			}
			return api.ResetPassword(tx, id, pid, hash, "operator:local")
		})
		if err == nil {
			fmt.Println("新密码（登录后请立即修改）：", password)
		}
		return err
	case args[0] == "check" && len(args) == 1:
		problems, err := api.Hourly(db)
		if err != nil {
			return err
		}
		if len(problems) > 0 {
			return errors.New(strings.Join(problems, "\n"))
		}
		fmt.Println("账本平衡，审计日志完好")
		return nil
	case args[0] == "resume" && len(args) == 1:
		if err := needOperator(); err != nil {
			return err
		}
		return db.Write(func(tx *sql.Tx) error { return ledger.Resume(tx, operator) })
	}
	return errors.New("命令不正确，用 -h 查看用法")
}

func serve(data, listen string, proxy, browser bool) error {
	if err := os.MkdirAll(data, 0o700); err != nil {
		return fmt.Errorf("无法创建数据目录，可用 -data 指定其他位置：%w", err)
	}
	// 已有数据库却没有密钥时不重新生成，否则节点身份会悄悄改变
	_, err := os.Stat(filepath.Join(data, "aimarket.db"))
	secrets, err := ident.LoadSecrets(data, errors.Is(err, os.ErrNotExist))
	if err != nil {
		return err
	}
	db, err := store.Open(data)
	if err != nil {
		return err
	}
	defer db.Close()
	s := &api.Server{DB: db, Secrets: secrets, Dir: data, Proxy: proxy, SendMail: api.SendMail, Assets: aimarket.Assets}

	if err := s.Init(); err != nil {
		return err
	}
	var owners int
	network := "local"
	if err := db.Read(func(tx *sql.Tx) error {
		if network, err = api.Network(tx); err != nil {
			return err
		}
		return tx.QueryRow("SELECT COUNT(*) FROM accounts WHERE role='owner'").Scan(&owners)
	}); err != nil {
		return err
	}
	if listen == "" {
		listen = "127.0.0.1:8480"
		if network == "lan" {
			listen = "0.0.0.0:8480"
		}
	}
	_, port, err := net.SplitHostPort(listen)
	if err != nil {
		return fmt.Errorf("监听地址不正确：%w", err)
	}
	url := "http://127.0.0.1:" + port + "/app/"
	ln, err := net.Listen("tcp", listen)
	if err != nil {
		if running(port, secrets.NodeID()) {
			fmt.Println("节点已在运行：", url)
			if browser {
				open(url)
			}
			return nil
		}
		return fmt.Errorf("无法监听 %s，可用 -listen 更换端口：%w", listen, err)
	}

	fmt.Printf("AI Market %s\n节点编号  %s\n数据目录  %s\n访问地址  %s\n", api.Version, secrets.NodeID(), data, url)
	if network == "lan" || !strings.HasPrefix(listen, "127.") {
		for _, ip := range lanAddresses() {
			fmt.Printf("内网地址  http://%s/app/\n", net.JoinHostPort(ip, port))
		}
		if !proxy {
			fmt.Println("提示：未启用 HTTPS，同一网络中的他人可能截获登录信息。")
		}
	}
	if owners == 0 {
		s.SetupToken = ident.NewCode()
		fmt.Println("设置口令 ", s.SetupToken, "（首次设置时使用，请勿外传）")
		url += "#/setup?token=" + s.SetupToken
	}
	fmt.Println("关闭此窗口即停止运行。")

	if network == "lan" {
		s.LocalAddrs = func() (out []string) {
			for _, ip := range lanAddresses() {
				out = append(out, "http://"+net.JoinHostPort(ip, port))
			}
			return
		}
	}
	// 先处理停机期间的时限，再接受请求
	if err := api.Sweep(db); err != nil {
		log.Println("处理超时失败：", err)
	}
	server := &http.Server{Handler: s.Handler(), ReadHeaderTimeout: 10 * time.Second, ReadTimeout: 30 * time.Second, WriteTimeout: 60 * time.Second, IdleTimeout: 2 * time.Minute}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	go s.Run(ctx)
	go func() {
		for {
			if problems, err := api.Hourly(db); err != nil {
				log.Println("定时检查失败：", err)
			} else if len(problems) > 0 {
				log.Println("发现问题：", strings.Join(problems, "; "))
			}
			select {
			case <-ctx.Done():
				return
			case <-time.After(time.Hour):
			}
		}
	}()
	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case <-time.After(20 * time.Second):
			}
			if err := api.Sweep(db); err != nil {
				log.Println("处理超时失败：", err)
			}
		}
	}()
	go func() {
		<-ctx.Done()
		c, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		server.Shutdown(c)
	}()
	if browser {
		open(url)
	}
	if err := server.Serve(ln); !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

// running 判断占用端口的是否为同一个节点（例如重复双击）。
func running(port, nodeID string) bool {
	c := http.Client{Timeout: 3 * time.Second}
	r, err := c.Get("http://127.0.0.1:" + port + "/api/v1/site")
	if err != nil {
		return false
	}
	defer r.Body.Close()
	var v struct {
		NodeID string `json:"node_id"`
	}
	return json.NewDecoder(r.Body).Decode(&v) == nil && v.NodeID == nodeID
}

// platformAddresses 在无法直接读取网卡的系统上替代 lanAddresses。
var platformAddresses func() []string

func lanAddresses() (out []string) {
	if platformAddresses != nil {
		return platformAddresses()
	}
	addrs, _ := net.InterfaceAddrs()
	for _, a := range addrs {
		if n, ok := a.(*net.IPNet); ok && n.IP.To4() != nil && n.IP.IsPrivate() {
			out = append(out, n.IP.String())
		}
	}
	return
}

func open(url string) {
	var c *exec.Cmd
	switch runtime.GOOS {
	case "windows":
		c = exec.Command("rundll32", "url.dll,FileProtocolHandler", url)
	case "darwin":
		c = exec.Command("open", url)
	default:
		c = exec.Command("xdg-open", url)
	}
	if c.Start() == nil {
		go c.Wait()
	}
}
