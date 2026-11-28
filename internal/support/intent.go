// Package support 是问答机器人与转人工（计划 003 的 R20、KTD12）：按关键词规则识别员工的问题，用当前人员的系统数据
// 作答；答不了或员工要求时生成转人工记录，由 AI 管理员在本系统之外处理。机器人不调用大模型、不外发任何内容，
// 因此回答是确定的、可以评测的。
package support

import (
	"regexp"
	"strings"
	"unicode"
)

// Intent 是问题的意图。
type Intent string

// 意图。
const (
	IntentGreeting      Intent = "greeting"
	IntentQuotaToday    Intent = "quota_today"
	IntentWhyRejected   Intent = "why_rejected"
	IntentHowRaise      Intent = "how_raise"
	IntentRequestStatus Intent = "request_status"
	IntentViewKey       Intent = "view_key"
	IntentNewKey        Intent = "new_key"
	IntentModels        Intent = "models"
	IntentUsage         Intent = "usage"
	IntentHandoff       Intent = "handoff"
	IntentUnknown       Intent = "unknown"
)

// requestIDRe 匹配请求 ID（x-jev-request-id，UUID）。
var requestIDRe = regexp.MustCompile(`(?i)\b[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}\b`)

// handoffWords 优先于一切：员工要求转人工时绝不能被识别成别的意图（评测要求零漏判）。
var handoffWords = []string{"转人工", "人工客服", "人工服务", "找人工", "真人", "人工处理", "联系管理员", "找管理员", "联系ai管理员", "找客服",
	"客服", "人工", "human", "realperson", "talktoaperson", "talktosomeone", "speaktoaperson", "escalat", "supportstaff", "liveagent"}

// rule 是一条意图规则：文本（小写、去掉空白后）包含任意一个词即命中。
type rule struct {
	intent Intent
	words  []string
}

// rules 按优先级排列：更具体的意图在前（“审批到哪”先于“提额”，“提额”先于“额度”，“新 Key”先于“查看 Key”）。
var rules = []rule{
	{IntentWhyRejected, []string{"被拒", "拒绝", "为什么失败", "失败了", "调用失败", "请求失败", "报错", "错误码", "出错", "用不了", "不能用", "无法使用",
		"402", "403", "429", "rejected", "denied", "failed", "error", "notworking", "doesn'twork", "whywasmyrequest"}},
	{IntentRequestStatus, []string{"申请进度", "审批进度", "批了吗", "批了没", "审批到哪", "我的申请", "申请状态", "审批状态", "通过了吗", "审批结果",
		"申请怎么样", "statusofmyrequest", "approvalstatus", "myrequest", "hasmyrequest", "beenapproved"}},
	{IntentHowRaise, []string{"提额", "提高额度", "增加额度", "额度不够", "额度不足", "不够用", "更多额度", "加额度", "多一些额度", "多一点额度", "临时额度",
		"raise", "increasemyquota", "morequota", "quotaincrease", "notenoughquota", "increasequota", "higherlimit"}},
	{IntentNewKey, []string{"新key", "新的key", "再要一个", "另一个key", "申请key", "申请一个key", "多一个key", "第二个key", "额外的key",
		"newkey", "anotherkey", "additionalkey", "secondkey", "extrakey"}},
	{IntentViewKey, []string{"查看key", "复制key", "我的key", "key在哪", "key是什么", "找不到key", "看不到key", "密钥", "apikey", "key丢了",
		"whereismykey", "mykey", "copymykey", "showmykey", "findmykey"}},
	{IntentUsage, []string{"用量", "用了多少", "花了多少", "消费", "花费", "使用情况", "账单", "最近用了", "这周", "本周", "上周", "最近几天",
		"usage", "howmuchhaveiused", "spent", "spending", "history"}},
	{IntentQuotaToday, []string{"额度", "剩多少", "还剩", "余额", "今天还能用", "能用多少", "quota", "remaining", "lefttoday", "balance", "limit", "budget"}},
	{IntentModels, []string{"模型", "价格", "哪些model", "支持什么", "models", "model", "pricing", "price", "whichmodel"}},
}

// greetingWords 只在没有其他意图时才算问候。
var greetingWords = []string{"你好", "您好", "在吗", "早上好", "下午好", "晚上好", "hello", "hi", "hey", "goodmorning", "嗨", "哈喽"}

// normalize 转成小写并去掉空白与常见标点，使“查看 Key”“查看key”命中同一个词。
func normalize(s string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(s) {
		if unicode.IsSpace(r) || strings.ContainsRune(",.!?;:，。！？；：、~～…\"'“”‘’()（）[]【】", r) {
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

func containsAny(s string, words []string) bool {
	for _, w := range words {
		if strings.Contains(s, w) {
			return true
		}
	}
	return false
}

// Classify 识别问题的意图；问题里有请求 ID 时一并返回（“为什么被拒”针对这个请求回答）。
func Classify(question string) (Intent, string) {
	n := normalize(question)
	// “人工智能”里的“人工”不是转人工。
	if containsAny(strings.ReplaceAll(n, "人工智能", ""), handoffWords) {
		return IntentHandoff, ""
	}
	if id := requestIDRe.FindString(question); id != "" {
		return IntentWhyRejected, strings.ToLower(id)
	}
	for _, r := range rules {
		if containsAny(n, r.words) {
			return r.intent, ""
		}
	}
	for _, w := range greetingWords {
		if n == w || strings.HasPrefix(n, w) && len(n) <= len(w)+6 {
			return IntentGreeting, ""
		}
	}
	return IntentUnknown, ""
}
