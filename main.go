package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"math/rand"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"time"
	"unsafe"
)

// ---------- Config ----------

const (
	ENDPOINT    = "https://discord.com/api/v9/unique-username/username-attempt-unauthed"
	PROXY_FILE  = "proxy.txt"
	LIST_FILE   = "list.txt"
	OUTPUT_FILE = "available.txt"
	CONFIG_FILE = "config.json"

	// Tuning
	CONCURRENCY          = 300
	RETRIES_PER_NAME     = 4
	REQUEST_TIMEOUT_SECS = 12
	BATCH_FLUSH          = 50
	BACKOFF_BASE         = 0.18
)

// ---------- Colors ----------

const (
	W = "\033[97;1m" // bright white
	G = "\033[92;1m" // bright green
	R = "\033[91;1m" // bright red
	B = "\033[94;1m" // bright blue
	X = "\033[0m"    // reset
)

func cAvailable(u string) string {
	return fmt.Sprintf("%s[%s%sAVAILABLE%s%s]%s %s%s%s", W, X, G, X, W, X, B, u, X)
}

func cTaken(u string) string {
	return fmt.Sprintf("%s[%s%sTAKEN%s%s]%s %s%s%s", W, X, R, X, W, X, B, u, X)
}

func cInfo(msg string) string {
	return fmt.Sprintf("%s[%s%sINFO%s%s]%s %s", W, X, B, X, W, X, msg)
}

// ---------- Enable ANSI on Windows (like colorama) ----------

func enableANSIColors() {
	if runtime.GOOS != "windows" {
		return
	}

	kernel32 := syscall.NewLazyDLL("kernel32.dll")
	getConsoleMode := kernel32.NewProc("GetConsoleMode")
	setConsoleMode := kernel32.NewProc("SetConsoleMode")

	h := uintptr(os.Stdout.Fd())
	if h == 0 {
		return
	}

	var mode uint32
	r1, _, _ := getConsoleMode.Call(h, uintptr(unsafe.Pointer(&mode)))
	if r1 == 0 {
		return
	}

	const ENABLE_VIRTUAL_TERMINAL_PROCESSING = 0x0004
	mode |= ENABLE_VIRTUAL_TERMINAL_PROCESSING

	setConsoleMode.Call(h, uintptr(mode))
}

// ---------- Types ----------

type Config struct {
	WebhookURL string `json:"webhook_url"`
}

type DiscordResp struct {
	Taken *bool `json:"taken"`
}

type ProxyPool struct {
	mu      sync.Mutex
	proxies []string
	idx     int
}

// ---------- Utils ----------

func (p *ProxyPool) Next() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.proxies) == 0 {
		return ""
	}
	v := p.proxies[p.idx]
	p.idx = (p.idx + 1) % len(p.proxies)
	return v
}

func loadConfig() Config {
	var cfg Config
	f, err := os.Open(CONFIG_FILE)
	if err != nil {
		return cfg
	}
	defer f.Close()

	if err := json.NewDecoder(f).Decode(&cfg); err != nil {
		return Config{}
	}
	return cfg
}

func normalizeProxyLine(line string) (string, bool) {
	line = strings.TrimSpace(line)
	if line == "" || strings.HasPrefix(line, "#") {
		return "", false
	}
	if strings.Contains(line, "@") {
		return "http://" + line, true
	}
	parts := strings.Split(line, ":")
	if len(parts) == 2 && parts[0] != "" && parts[1] != "" {
		return "http://" + line, true
	}
	return "", false
}

func loadProxies() []string {
	var proxies []string
	f, err := os.Open(PROXY_FILE)
	if err != nil {
		return proxies
	}
	defer f.Close()

	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := sc.Text()
		if p, ok := normalizeProxyLine(line); ok {
			proxies = append(proxies, p)
		}
	}
	return proxies
}

var usernameRe = regexp.MustCompile(`^[a-z0-9._]{2,32}$`)

func allowedUsername(u string) bool {
	return usernameRe.MatchString(u)
}

func sendWebhook(client *http.Client, webhookURL, username string) {
	if webhookURL == "" {
		return
	}
	payload := map[string]string{
		"content": fmt.Sprintf("`%s` is available", username),
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return
	}
	req, err := http.NewRequest("POST", webhookURL, bytes.NewReader(body))
	if err != nil {
		return
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, resp.Body)
}

func checkOnce(username, proxyURL string) *bool {
	bodyMap := map[string]string{"username": username}
	body, err := json.Marshal(bodyMap)
	if err != nil {
		return nil
	}

	tr := &http.Transport{
		Proxy: func(_ *http.Request) (*url.URL, error) {
			if proxyURL == "" {
				return nil, nil
			}
			return url.Parse(proxyURL)
		},
		MaxIdleConnsPerHost: CONCURRENCY * 2,
	}
	client := &http.Client{
		Timeout:   time.Duration(REQUEST_TIMEOUT_SECS) * time.Second,
		Transport: tr,
	}

	req, err := http.NewRequest("POST", ENDPOINT, bytes.NewReader(body))
	if err != nil {
		return nil
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/140.0.0.0 Safari/537.36")
	req.Header.Set("Origin", "https://discord.com")
	req.Header.Set("Referer", "https://discord.com/")

	resp, err := client.Do(req)
	if err != nil {
		return nil
	}
	defer resp.Body.Close()

	status := resp.StatusCode
	if status == 200 {
		var dr DiscordResp
		if err := json.NewDecoder(resp.Body).Decode(&dr); err != nil {
			return nil
		}
		if dr.Taken == nil {
			return nil
		}
		available := !*dr.Taken
		return &available
	}

	switch status {
	case 401, 403, 409, 429, 500, 502, 520, 521, 522, 523:
		return nil
	default:
		return nil
	}
}

func appendToFile(path string, lines []string) {
	if len(lines) == 0 {
		return
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0644)
	if err != nil {
		return
	}
	defer f.Close()
	for _, l := range lines {
		_, _ = f.WriteString(l + "\n")
	}
}

// ---------- Username sources ----------

// from list.txt (unchanged)
func iterFromList() []string {
	f, err := os.Open(LIST_FILE)
	if err != nil {
		fmt.Println(cInfo(fmt.Sprintf("`%s` not found. Put one username per line.", LIST_FILE)))
		return nil
	}
	defer f.Close()

	seen := make(map[string]struct{})
	var out []string

	sc := bufio.NewScanner(f)
	for sc.Scan() {
		u := strings.TrimSpace(sc.Text())
		if u == "" {
			continue
		}
		if !allowedUsername(u) {
			continue
		}
		if _, ok := seen[u]; ok {
			continue
		}
		seen[u] = struct{}{}
		out = append(out, u)
	}
	return out
}

func sourceFromSlice(slice []string) func(context.Context, chan<- string) {
	return func(ctx context.Context, ch chan<- string) {
		for _, u := range slice {
			select {
			case <-ctx.Done():
				return
			case ch <- u:
			}
		}
	}
}

// generate ALL 4-char [a-z0-9] combos, then shuffle
func all4CharCombos() []string {
	alphabet := "abcdefghijklmnopqrstuvwxyz0123456789"
	n := len(alphabet)
	total := n * n * n * n // 36^4 = 1,679,616
	combos := make([]string, 0, total)

	for i := 0; i < n; i++ {
		for j := 0; j < n; j++ {
			for k := 0; k < n; k++ {
				for l := 0; l < n; l++ {
					u := string([]byte{alphabet[i], alphabet[j], alphabet[k], alphabet[l]})
					combos = append(combos, u)
				}
			}
		}
	}
	return combos
}

// generate ALL 4-letter [a-z] combos, then shuffle
func all4LetterCombos() []string {
	alphabet := "abcdefghijklmnopqrstuvwxyz"
	n := len(alphabet)
	total := n * n * n * n // 26^4 = 456,976
	combos := make([]string, 0, total)

	for i := 0; i < n; i++ {
		for j := 0; j < n; j++ {
			for k := 0; k < n; k++ {
				for l := 0; l < n; l++ {
					u := string([]byte{alphabet[i], alphabet[j], alphabet[k], alphabet[l]})
					combos = append(combos, u)
				}
			}
		}
	}
	return combos
}

// random order source for all 4-char
func sourceAll4CharRandom() func(context.Context, chan<- string) {
	combos := all4CharCombos()
	rand.Shuffle(len(combos), func(i, j int) {
		combos[i], combos[j] = combos[j], combos[i]
	})
	return sourceFromSlice(combos)
}

// random order source for all 4-letter
func sourceAll4LettersRandom() func(context.Context, chan<- string) {
	combos := all4LetterCombos()
	rand.Shuffle(len(combos), func(i, j int) {
		combos[i], combos[j] = combos[j], combos[i]
	})
	return sourceFromSlice(combos)
}

// ---------- Core runner ----------

func runChecker(usernameSource func(context.Context, chan<- string), proxies *ProxyPool, webhookURL string) {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()

	jobs := make(chan string, CONCURRENCY*4)
	var wg sync.WaitGroup

	var outMu sync.Mutex
	availBuf := make([]string, 0, BATCH_FLUSH)

	webhookClient := &http.Client{
		Timeout: time.Duration(REQUEST_TIMEOUT_SECS) * time.Second,
	}

	worker := func() {
		defer wg.Done()
		for {
			select {
			case <-ctx.Done():
				return
			case u, ok := <-jobs:
				if !ok {
					return
				}

				attempt := 0
				var result *bool
				for attempt < RETRIES_PER_NAME && result == nil {
					attempt++
					proxy := proxies.Next()
					result = checkOnce(u, proxy)
					if result == nil {
						backoff := BACKOFF_BASE*math.Pow(1.5, float64(attempt-1)) + rand.Float64()*0.15
						time.Sleep(time.Duration(backoff * float64(time.Second)))
					}
				}

				if result == nil {
					// give up silently
					continue
				}

				if *result {
					outMu.Lock()
					fmt.Println(cAvailable(u))
					availBuf = append(availBuf, u)
					if len(availBuf) >= BATCH_FLUSH {
						appendToFile(OUTPUT_FILE, availBuf)
						availBuf = availBuf[:0]
					}
					outMu.Unlock()

					if webhookURL != "" {
						go sendWebhook(webhookClient, webhookURL, u)
					}
				} else {
					outMu.Lock()
					fmt.Println(cTaken(u))
					outMu.Unlock()
				}
			}
		}
	}

	for i := 0; i < CONCURRENCY; i++ {
		wg.Add(1)
		go worker()
	}

	go func() {
		defer close(jobs)
		usernameSource(ctx, jobs)
	}()

	wg.Wait()

	outMu.Lock()
	if len(availBuf) > 0 {
		appendToFile(OUTPUT_FILE, availBuf)
	}
	outMu.Unlock()
}

// ---------- Main ----------

func main() {
	enableANSIColors()
	rand.Seed(time.Now().UnixNano())

	cfg := loadConfig()
	webhookURL := strings.TrimSpace(cfg.WebhookURL)
	proxies := loadProxies()
	pp := &ProxyPool{proxies: proxies}

	// truncate output file
	_ = os.WriteFile(OUTPUT_FILE, []byte{}, 0644)

	fmt.Println()
	fmt.Println(cInfo("1) Check usernames from list.txt (FAST)"))
	fmt.Println(cInfo("2) Check ALL 4-char [a-z0-9] usernames (RANDOM ORDER)"))
	fmt.Println(cInfo("3) Check ONLY 4-letter [a-z] usernames (RANDOM ORDER)"))
	fmt.Printf("%s[%s%s?%s%s]%s Choose 1, 2 or 3: ", W, X, B, X, W, X)

	var choice string
	fmt.Scanln(&choice)

	switch choice {
	case "1":
		usernames := iterFromList()
		if len(usernames) == 0 {
			fmt.Println(cInfo("No valid usernames found in list.txt"))
			return
		}
		runChecker(sourceFromSlice(usernames), pp, webhookURL)
	case "2":
		fmt.Println(cInfo("This will stream through 1,679,616 combos in random order. You can Ctrl+C anytime."))
		runChecker(sourceAll4CharRandom(), pp, webhookURL)
	case "3":
		fmt.Println(cInfo("This will stream through 456,976 combos in random order. You can Ctrl+C anytime."))
		runChecker(sourceAll4LettersRandom(), pp, webhookURL)
	default:
		fmt.Println(cInfo("Invalid choice, defaulting to option 1 (list.txt)."))
		usernames := iterFromList()
		if len(usernames) == 0 {
			fmt.Println(cInfo("No valid usernames found in list.txt"))
			return
		}
		runChecker(sourceFromSlice(usernames), pp, webhookURL)
	}
}
