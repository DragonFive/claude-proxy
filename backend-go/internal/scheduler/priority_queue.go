package scheduler

import (
	"sort"
	"sync"
	"sync/atomic"

	"github.com/BenedictKing/claude-proxy/internal/config"
	"github.com/BenedictKing/claude-proxy/internal/metrics"
)

// PriorityQueue 单个优先级队列
type PriorityQueue struct {
	Priority  int     // 优先级值
	Channels  []int   // 该优先级下的渠道索引列表
	nextIndex uint64  // 轮询位置（原子操作）
}

// PriorityQueueManager 优先级队列管理器
// 管理多个优先级队列，支持同优先级内 Round Robin 负载均衡
type PriorityQueueManager struct {
	mu             sync.RWMutex
	queues         map[int]*PriorityQueue // key: priority 值
	sortedPriority []int                  // 排序后的优先级列表（从小到大）
}

// NewPriorityQueueManager 创建优先级队列管理器
func NewPriorityQueueManager() *PriorityQueueManager {
	return &PriorityQueueManager{
		queues:         make(map[int]*PriorityQueue),
		sortedPriority: []int{},
	}
}

// RebuildFromChannels 从渠道列表重建优先级队列
// 应在配置变更时调用
func (m *PriorityQueueManager) RebuildFromChannels(channels []ChannelInfo) {
	m.mu.Lock()
	defer m.mu.Unlock()

	// 清空旧队列
	m.queues = make(map[int]*PriorityQueue)
	m.sortedPriority = []int{}

	// 按优先级分组
	priorityMap := make(map[int][]int)
	for _, ch := range channels {
		if ch.Status == "active" {
			priorityMap[ch.Priority] = append(priorityMap[ch.Priority], ch.Index)
		}
	}

	// 构建队列
	for priority, indices := range priorityMap {
		m.queues[priority] = &PriorityQueue{
			Priority:  priority,
			Channels:  indices,
			nextIndex: 0,
		}
		m.sortedPriority = append(m.sortedPriority, priority)
	}

	// 排序优先级（数字越小优先级越高）
	sort.Ints(m.sortedPriority)
}

// SortedPriorities 获取排序后的优先级列表
func (m *PriorityQueueManager) SortedPriorities() []int {
	m.mu.RLock()
	defer m.mu.RUnlock()

	result := make([]int, len(m.sortedPriority))
	copy(result, m.sortedPriority)
	return result
}

// GetNextChannel 从指定优先级获取下一个渠道（Round Robin）
// 返回渠道索引和是否成功
func (m *PriorityQueueManager) GetNextChannel(priority int) (int, bool) {
	m.mu.RLock()
	defer m.mu.RUnlock()

	queue, exists := m.queues[priority]
	if !exists || len(queue.Channels) == 0 {
		return -1, false
	}

	// 原子递增并取模，实现 Round Robin
	idx := atomic.AddUint64(&queue.nextIndex, 1) - 1
	channelIdx := queue.Channels[idx%uint64(len(queue.Channels))]
	return channelIdx, true
}

// GetNextHealthyChannel 从指定优先级获取下一个健康的渠道
// 会跳过已失败的渠道和不健康的渠道
// 返回渠道索引和是否成功
func (m *PriorityQueueManager) GetNextHealthyChannel(
	priority int,
	failedChannels map[int]bool,
	metricsManager *metrics.MetricsManager,
	getUpstream func(int) *config.UpstreamConfig,
) (int, bool) {
	m.mu.RLock()
	queue, exists := m.queues[priority]
	if !exists || len(queue.Channels) == 0 {
		m.mu.RUnlock()
		return -1, false
	}

	// 复制渠道列表用于遍历
	channels := make([]int, len(queue.Channels))
	copy(channels, queue.Channels)
	queueLen := len(channels)

	// 获取当前轮询起点
	startIdx := atomic.AddUint64(&queue.nextIndex, 1) - 1
	m.mu.RUnlock()

	// 从当前位置开始遍历，尝试所有渠道
	for i := 0; i < queueLen; i++ {
		idx := (int(startIdx) + i) % queueLen
		channelIdx := channels[idx]

		// 跳过已失败的渠道
		if failedChannels[channelIdx] {
			continue
		}

		// 检查渠道健康状态
		upstream := getUpstream(channelIdx)
		if upstream == nil || len(upstream.APIKeys) == 0 {
			continue
		}

		if metricsManager.IsChannelHealthyWithKeys(upstream.BaseURL, upstream.APIKeys) {
			return channelIdx, true
		}
	}

	return -1, false
}

// GetNextInPriority 从指定优先级获取下一个可用渠道（跳过已失败的）
// 用于亲和性降级时在同优先级内寻找替代渠道
func (m *PriorityQueueManager) GetNextInPriority(
	priority int,
	failedChannels map[int]bool,
) (int, bool) {
	m.mu.RLock()
	defer m.mu.RUnlock()

	queue, exists := m.queues[priority]
	if !exists || len(queue.Channels) == 0 {
		return -1, false
	}

	// 获取当前轮询位置
	startIdx := atomic.AddUint64(&queue.nextIndex, 1) - 1

	// 遍历所有渠道，找到第一个未失败的
	for i := 0; i < len(queue.Channels); i++ {
		idx := (int(startIdx) + i) % len(queue.Channels)
		channelIdx := queue.Channels[idx]

		if !failedChannels[channelIdx] {
			return channelIdx, true
		}
	}

	return -1, false
}

// GetChannelPriority 获取渠道所属的优先级
func (m *PriorityQueueManager) GetChannelPriority(channelIndex int) (int, bool) {
	m.mu.RLock()
	defer m.mu.RUnlock()

	for priority, queue := range m.queues {
		for _, idx := range queue.Channels {
			if idx == channelIndex {
				return priority, true
			}
		}
	}
	return 0, false
}

// GetQueueSize 获取指定优先级队列的大小
func (m *PriorityQueueManager) GetQueueSize(priority int) int {
	m.mu.RLock()
	defer m.mu.RUnlock()

	if queue, exists := m.queues[priority]; exists {
		return len(queue.Channels)
	}
	return 0
}

// GetStats 获取队列统计信息（用于调试）
func (m *PriorityQueueManager) GetStats() map[string]interface{} {
	m.mu.RLock()
	defer m.mu.RUnlock()

	stats := make(map[string]interface{})
	stats["total_priorities"] = len(m.sortedPriority)
	stats["sorted_priorities"] = m.sortedPriority

	queuesInfo := make(map[int]map[string]interface{})
	for priority, queue := range m.queues {
		queuesInfo[priority] = map[string]interface{}{
			"channels":   queue.Channels,
			"next_index": atomic.LoadUint64(&queue.nextIndex),
		}
	}
	stats["queues"] = queuesInfo

	return stats
}
