package test

import (
	"fmt"
	"log"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/net/html"
)

// Crawler 爬虫核心结构
type Crawler struct {
	visited   map[string]struct{} // 去重集合
	mu        sync.RWMutex        // 保护 visited
	jobs      chan string         // 任务队列（核心channel）
	wg        sync.WaitGroup      // 等待所有任务完成
	workers   int                 // worker数量
	client    *http.Client        // HTTP客户端
	baseHost  string              // 限制爬取的域名
	maxPages  int64               // 最大爬取页数（0表示不限制）
	pageCount int64               // 当前已爬取页数
}

// NewCrawler 创建爬虫实例
func NewCrawler(workers int, baseHost string, maxPages int64) *Crawler {
	return &Crawler{
		visited:  make(map[string]struct{}),
		jobs:     make(chan string, 1000), // 有缓冲channel，缓解阻塞
		workers:  workers,
		baseHost: baseHost,
		maxPages: maxPages,
		client: &http.Client{
			Timeout: 10 * time.Second,
		},
	}
}

// Run 启动爬虫，从startURL开始，直到没有新的a标签或达到上限
func (c *Crawler) Run(startURL string) {
	// 启动固定数量的worker goroutine（并发核心）
	for i := 0; i < c.workers; i++ {
		go c.worker()
	}

	// 投递种子URL
	c.wg.Add(1)
	c.jobs <- startURL

	// 阻塞等待所有任务处理完毕
	c.wg.Wait()
	close(c.jobs) // 安全关闭channel，worker退出

	fmt.Printf("\n✅ 爬取结束，共处理 %d 个页面\n", atomic.LoadInt64(&c.pageCount))
}

// worker 从jobs channel消费URL并处理
func (c *Crawler) worker() {
	for urlStr := range c.jobs {
		c.process(urlStr)
		c.wg.Done() // 当前任务完成
	}
}

// process 处理单个页面：请求 -> 解析 -> 提取链接 -> 投递新任务
func (c *Crawler) process(urlStr string) {
	// 1. 检查是否已达上限
	if c.maxPages > 0 {
		if atomic.LoadInt64(&c.pageCount) >= c.maxPages {
			return
		}
	}

	// 2. 去重检查（双重检查，减少无效请求）
	c.mu.Lock()
	if _, exists := c.visited[urlStr]; exists {
		c.mu.Unlock()
		return
	}
	c.visited[urlStr] = struct{}{}
	c.mu.Unlock()

	atomic.AddInt64(&c.pageCount, 1)
	fmt.Printf("[🔍 Worker] 正在爬取 (%d): %s\n", atomic.LoadInt64(&c.pageCount), urlStr)

	// 3. 发起HTTP请求
	req, err := http.NewRequest("GET", urlStr, nil)
	if err != nil {
		return
	}
	req.Header.Set("User-Agent", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.0")

	resp, err := c.client.Do(req)
	if err != nil {
		log.Printf("请求失败 %s: %v", urlStr, err)
		return
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return
	}

	// 只解析HTML内容
	contentType := resp.Header.Get("Content-Type")
	if contentType != "" && !strings.Contains(contentType, "text/html") {
		return
	}

	// 4. 解析HTML文档
	doc, err := html.Parse(resp.Body)
	if err != nil {
		log.Printf("HTML解析失败 %s: %v", urlStr, err)
		return
	}

	// 5. 递归遍历DOM树，提取所有<a href="...">
	links := c.extractLinks(doc, urlStr)

	// 6. 将新链接投递到jobs channel，实现递归爬取
	for _, link := range links {
		// 域名过滤：只爬取指定域名下的页面，防止爬到整个互联网
		// if !c.isSameHost(link) {
		// 	continue
		// }

		// 快速判断是否已经入队（减少锁竞争）
		c.mu.RLock()
		_, visited := c.visited[link]
		c.mu.RUnlock()
		if visited {
			continue
		}

		// 投递新任务到channel
		c.wg.Add(1)
		select {
		case c.jobs <- link:
			// 正常投递
		default:
			// channel已满时，异步投递避免阻塞worker
			go func(l string) {
				c.jobs <- l
			}(link)
		}
	}
}

// extractLinks 遍历DOM树，提取所有a标签的href并转为绝对URL
func (c *Crawler) extractLinks(n *html.Node, baseURL string) []string {
	var links []string

	var walk func(*html.Node)
	walk = func(n *html.Node) {
		if n.Type == html.ElementNode && n.Data == "a" {
			for _, attr := range n.Attr {
				if attr.Key == "href" {
					href := strings.TrimSpace(attr.Val)
					if resolved := c.resolveURL(baseURL, href); resolved != "" {
						links = append(links, resolved)
					}
					break
				}
			}
		}
		for child := n.FirstChild; child != nil; child = child.NextSibling {
			walk(child)
		}
	}
	walk(n)
	return links
}

// resolveURL 将相对路径解析为绝对URL，并过滤无效协议
func (c *Crawler) resolveURL(base, href string) string {
	href = strings.TrimSpace(href)
	if href == "" || href == "#" ||
		strings.HasPrefix(href, "javascript:") ||
		strings.HasPrefix(href, "mailto:") ||
		strings.HasPrefix(href, "tel:") ||
		strings.HasPrefix(href, "data:") {
		return ""
	}

	baseURL, err := url.Parse(base)
	if err != nil {
		return ""
	}
	hrefURL, err := url.Parse(href)
	if err != nil {
		return ""
	}
	return baseURL.ResolveReference(hrefURL).String()
}

// isSameHost 检查链接是否属于目标域名（防止无限外扩）
func (c *Crawler) isSameHost(link string) bool {
	u, err := url.Parse(link)
	if err != nil {
		return false
	}
	// 支持主域名及其子域名
	return u.Host == c.baseHost || strings.HasSuffix(u.Host, "."+c.baseHost)
}

func fetchTest() {
	// 参数：20个并发worker，限制baidu.com域名，最多爬1000页
	crawler := NewCrawler(20, "baidu.com", 1000)
	crawler.Run("https://www.baidu.com")
}
