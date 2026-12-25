package test

import (
	"encoding/binary"
	"io"
	"net"
	"sort"
)

type ListNode struct {
	Val  int
	Next *ListNode
}

func reverseList(head *ListNode) *ListNode {
	var prev *ListNode // 前一个节点，初始为 nil
	curr := head       // 当前节点

	for curr != nil {
		next := curr.Next // 暂存下一个节点
		curr.Next = prev  // 反转指针
		prev = curr       // prev 前移
		curr = next       // curr 前移
	}

	return prev // 最后 prev 指向新的头节点
}

func min2DPathSum(source [][]int) int {
	// 先判断数组是否为空
	if len(source) == 0 || len(source[0]) == 0 {
		return 0
	}

	// 行列数目
	m, n := len(source), len(source[0])
	// 构造一个动态规划表
	dp := make([][]int, m)
	for i := range dp {
		dp[i] = make([]int, n)
	}

	// 左上角第一个元素
	dp[0][0] = source[0][0]

	// 第一行，从左往右计算填充
	for j := 1; j < n; j++ {
		dp[0][j] = dp[0][j-1] + source[0][j]
	}
	// 第一列，从上往下计算填充
	for i := 1; i < m; i++ {
		dp[i][0] = dp[i-1][0] + source[i][0]
	}

	// 逐行进行动态规划，计算最优的路径
	for i := 1; i < m; i++ {
		for j := 1; j < n; j++ {
			dp[i][j] = min(dp[i-1][j], dp[i][j-1]) + source[i][j]
		}
	}
	return dp[m-1][n-1]
}

func minPathSum2(source [][]int) int {
	if len(source) == 0 || len(source[0]) == 0 {
		return 0
	}

	m, n := len(source), len(source[0])
	dp := make([]int, n)

	for i := 0; i < m; i++ {
		for j := 0; j < n; j++ {
			if i == 0 && j == 0 {
				dp[j] = source[0][0]
			} else if i == 0 {
				dp[j] = dp[j-1] + source[i][j] // 第一行，从左往右
			} else if j == 0 {
				dp[j] = dp[j] + source[i][j] // 第一列：从上（dp[j]是上一行的值）
			} else {
				// dp[j] 此刻是"上方"（上一行同列），dp[j-1] 已更新过，是"左方"
				dp[j] = min(dp[j], dp[j-1]) + source[i][j]
			}
		}
	}
	return dp[n-1]
}

func symbolMatchAll(s string) bool {
	// 如果字符序列数目是奇数，则无法匹配，返回false
	if len(s)%2 != 0 {
		return false
	}

	// 右括号 → 左括号 的映射，标记查到右括号该配谁
	pairs := map[byte]byte{
		')': '(',
		']': '[',
		'}': '{',
	}
	// 左括号 → 右括号 的映射，标记查到左括号该配谁
	leftPairs := map[byte]byte{
		'(': ')',
		'[': ']',
		'{': '}',
	}

	// 构造一个切片，用于模拟栈
	stack := make([]byte, 0, len(s)/2)

	for i := 0; i < len(s); i++ {
		c := s[i]
		if left, isRight := pairs[c]; isRight {
			// 右括号：栈空或不匹配 → false，目的是确定是按照左右的先后顺序出现的
			if len(stack) == 0 || stack[len(stack)-1] != left {
				return false
			}
			// 匹配：栈顶元素出栈
			stack = stack[:len(stack)-1]
		} else {
			// 非右，判断是否是左，否则就是普通字符，直接退出
			if _, isLeft := leftPairs[c]; !isLeft {
				return false
			}
			// 左括号：入栈
			stack = append(stack, c)
		}
	}

	return len(stack) == 0
}

func removeLastIndexNode(head *ListNode, n int) *ListNode {
	// 构造虚拟头，用于指向头结点，可能删除头结点
	dummy := &ListNode{Next: head}
	fast, slow := dummy, dummy

	// fast 先走 n+1 步，使 fast 领先 slow n+1 个位置
	for i := 1; i <= n+1; i++ {
		fast = fast.Next
	}

	// 双指针同步前进，fast 指向 nil 时，说明已经到列表终点了，此时 slow 停在待删节点的前置节点
	for fast != nil {
		fast = fast.Next
		slow = slow.Next
	}

	// 删除 slow 的下一个节点，即 待删节点
	slow.Next = slow.Next.Next

	return dummy.Next
}

// 字母异位词分组
func groupAnagrams(strs []string) [][]string {
	mp := map[string][]string{}
	for _, str := range strs {
		s := []byte(str)
		sort.Slice(s, func(i, j int) bool { return s[i] < s[j] })
		sortedStr := string(s)
		mp[sortedStr] = append(mp[sortedStr], str)
	}
	ans := make([][]string, 0, len(mp))
	for _, v := range mp {
		ans = append(ans, v)
	}
	return ans
}

// 固定长度的消息写入
func writeMessage(conn net.Conn, data []byte) error {
	var header [4]byte
	binary.BigEndian.PutUint32(header[:], uint32(len(data)))

	if _, err := conn.Write(header[:]); err != nil {
		return err
	}

	_, err := conn.Write(data)
	return err
}

// 固定长度的消息读取
func readMessage(conn net.Conn) ([]byte, error) {
	var header [4]byte

	if _, err := io.ReadFull(conn, header[:]); err != nil {
		return nil, err
	}

	length := binary.BigEndian.Uint32(header[:])

	data := make([]byte, length)

	if _, err := io.ReadFull(conn, data); err != nil {
		return nil, err
	}

	return data, nil
}
