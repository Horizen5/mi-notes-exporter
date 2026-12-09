package minote

import (
	"context"
	"errors"
)

// Friendly 把任何后端错误翻成一句能直接放在界面上的中文。
//
// 界面只允许看到这里的结果；HTTP 状态码、接口路径、JSON 响应体一律通过
// log 事件进「实时同步日志」，绝不拼进提示条 —— 之前弹窗顶上糊一片
// {"R":401,"S":"Err","D":"https://..."} 就是这么来的。
func Friendly(err error) string {
	if err == nil {
		return ""
	}
	if errors.Is(err, context.Canceled) {
		return "已手动停止同步"
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "请求超时，网络可能不太稳定"
	}
	if errors.Is(err, ErrNeedHumanVerify) {
		return "小米要求人工验证，请重新扫码或用网页登录"
	}
	var ae *APIError
	if errors.As(err, &ae) {
		switch {
		case ae.Code == "70016" || ae.Code == "-104":
			return "登录凭证已过期，请点「重新登录」"
		case ae.Status == 401 || ae.Status == 403 || ae.Code == "401" || ae.Code == "403":
			return "登录凭证已失效，请点「重新登录」"
		case ae.Status == 429 || ae.Code == "429" || ae.Code == "-20001":
			return "请求太频繁，小米暂时限流了，稍等一会儿再试"
		case ae.Status >= 500:
			return "小米服务端临时异常，稍后再试"
		case ae.Status == 404:
			return "云端没有找到这条内容，可能已被删除"
		case ae.Stage == "network":
			return "网络不通，检查一下网络或代理再试"
		case ae.Stage == "续期":
			return "登录凭证续期失败，需要重新登录"
		case ae.Stage == "续期后校验":
			return "续期后仍被拒绝，请重新登录"
		}
		if ae.Stage != "" {
			return ae.Stage + "没成功，展开日志看详情"
		}
		return "同步没完成，展开日志看详情"
	}
	// 兜底：宁可给一句笼统的话，也不把原始错误贴到界面上
	return "操作没完成，展开下方日志看详情"
}
