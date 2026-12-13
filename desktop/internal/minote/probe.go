package minote

import "context"

// QRProbe 是两步握手的结果快照，供 --probe-qr 与联调打印用。
type QRProbe struct {
	Callback   string `json:"callback"`
	QS         string `json:"qs"`
	SignOK     bool   `json:"signOk"`
	SID        string `json:"sid"`
	Silent     bool   `json:"silent"` // 服务端直接静默登录（code=0 带 location），无需二维码
	QR         string `json:"qr"`
	LP         string `json:"lp"`
	ImageBytes int    `json:"imageBytes"`
}

// ProbeQR 打一遍真实接口：先握手拿官方 callback/qs/_sign，再申请二维码。
// 返回 Qr、Lp 非空且 ImageBytes > 0 才算通；出现 10025 会作为错误原样带出。
func (a *Auth) ProbeQR(ctx context.Context) (QRProbe, error) {
	p, err := a.requestLoginParams(ctx)
	if err != nil {
		return QRProbe{}, err
	}
	res := QRProbe{Callback: p.Callback, QS: p.QS, SignOK: p.Sign != "", SID: p.SID, Silent: p.Silent}
	if p.Silent {
		// 静默登录分支没有 callback，本来就不该去申请二维码
		return res, nil
	}

	qr, lp, _, err := a.requestLoginURL(ctx, p)
	if err != nil {
		return res, err
	}
	res.QR, res.LP = qr, lp
	if png, err := a.fetchQRImage(ctx, qr); err == nil {
		res.ImageBytes = len(png)
	}
	return res, nil
}
