package email

import (
	"bytes"
	"html/template"
	"net/url"
	"strings"
)

// BrandedActionEmail is the shared M5.1 transactional email card
// used by account invitations and pulse invitations. It borrows the
// visual language from the prototype in Invitation Email.html while
// staying self-contained for real email clients: no external CSS, no
// images, no tracking pixels.
type BrandedActionEmail struct {
	Preheader      string
	BrandInitial   string
	BrandName      string
	Kicker         string
	Title          string
	Lede           string
	SenderInitials string
	SenderName     string
	SenderRole     string
	Paragraphs     []string
	CTALabel       string
	CTAURL         string
	ExpiresLabel   string
	FallbackLabel  string
	RowsTitle      string
	Rows           []BrandedActionRow
	SecurityTitle  string
	SecurityBody   string
	Signoff        string
	SignoffName    string
	FooterBrand    string
	FooterBody     string
	DashboardURL   string
}

type BrandedActionRow struct {
	Number      string
	Title       string
	Description string
}

// RenderBrandedActionHTML renders a table-light HTML email. All
// dynamic content is escaped by html/template.
func RenderBrandedActionHTML(in BrandedActionEmail) string {
	in.BrandInitial = defaultText(in.BrandInitial, "O")
	in.BrandName = defaultText(in.BrandName, "Offsite HR Dashboard")
	in.CTALabel = defaultText(in.CTALabel, "Open dashboard")
	in.FallbackLabel = defaultText(in.FallbackLabel, "If the button doesn't work, paste this URL")
	in.FooterBrand = defaultText(in.FooterBrand, in.BrandName)
	in.CTAURL = safeEmailURL(in.CTAURL, "#")
	in.DashboardURL = safeEmailURL(in.DashboardURL, "")

	var b bytes.Buffer
	if err := brandedActionTemplate.Execute(&b, in); err != nil {
		return ""
	}
	return b.String()
}

func defaultText(v, fallback string) string {
	v = strings.TrimSpace(v)
	if v == "" {
		return fallback
	}
	return v
}

func safeEmailURL(raw, fallback string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return fallback
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return fallback
	}
	switch strings.ToLower(u.Scheme) {
	case "http", "https":
		return raw
	default:
		return fallback
	}
}

// Initials returns a compact sender mark for branded email avatars.
func Initials(full string) string {
	full = strings.TrimSpace(full)
	if full == "" {
		return "O"
	}
	parts := strings.Fields(full)
	if len(parts) == 1 {
		r := []rune(parts[0])
		if len(r) == 0 {
			return "O"
		}
		return strings.ToUpper(string(r[0]))
	}
	var out []rune
	for _, part := range parts[:2] {
		r := []rune(part)
		if len(r) > 0 {
			out = append(out, r[0])
		}
	}
	if len(out) == 0 {
		return "O"
	}
	return strings.ToUpper(string(out))
}

var brandedActionTemplate = template.Must(template.New("branded-action-email").Parse(`<!doctype html>
<html lang="en">
<head>
  <meta charset="utf-8">
  <meta name="viewport" content="width=device-width, initial-scale=1">
  <title>{{.BrandName}}</title>
</head>
<body style="margin:0;background:#F6F8FC;color:#425466;font-family:-apple-system,BlinkMacSystemFont,'Segoe UI',Roboto,Arial,sans-serif;">
  {{if .Preheader}}<div style="display:none;max-height:0;overflow:hidden;opacity:0;color:transparent;">{{.Preheader}}</div>{{end}}
  <table role="presentation" width="100%" cellspacing="0" cellpadding="0" style="background:#F6F8FC;margin:0;padding:32px 16px;">
    <tr>
      <td align="center">
        <table role="presentation" width="100%" cellspacing="0" cellpadding="0" style="max-width:640px;background:#FFFFFF;border:1px solid #E6ECF4;border-radius:16px;overflow:hidden;box-shadow:0 18px 40px rgba(10,37,64,0.08);">
          <tr>
            <td style="height:6px;background:linear-gradient(90deg,#635BFF 0%,#EC4899 55%,#7DD3FC 100%);font-size:0;line-height:0;">&nbsp;</td>
          </tr>
          <tr>
            <td style="padding:42px 40px 36px;">
              <table role="presentation" cellspacing="0" cellpadding="0" style="margin-bottom:34px;">
                <tr>
                  <td style="width:38px;height:38px;border-radius:10px;background:linear-gradient(135deg,#635BFF 0%,#EC4899 100%);color:#FFFFFF;text-align:center;font-family:Georgia,'Times New Roman',serif;font-size:22px;line-height:38px;box-shadow:0 8px 18px rgba(99,91,255,0.26);">{{.BrandInitial}}</td>
                  <td style="padding-left:12px;">
                    <div style="font-family:Georgia,'Times New Roman',serif;font-size:23px;line-height:1.1;color:#0A2540;">{{.BrandName}}</div>
                  </td>
                </tr>
              </table>

              {{if .Kicker}}<div style="font-size:11px;letter-spacing:0.14em;text-transform:uppercase;color:#635BFF;margin-bottom:10px;">— {{.Kicker}}</div>{{end}}
              <h1 style="margin:0 0 18px;font-family:Georgia,'Times New Roman',serif;font-size:38px;line-height:1.08;font-weight:400;color:#0A2540;">{{.Title}}</h1>
              {{if .Lede}}<p style="margin:0 0 24px;font-family:Georgia,'Times New Roman',serif;font-size:19px;line-height:1.45;font-style:italic;color:#425466;">{{.Lede}}</p>{{end}}

              {{if .SenderName}}
              <table role="presentation" width="100%" cellspacing="0" cellpadding="0" style="margin:0 0 26px;background:#F6F8FC;border:1px solid #E6ECF4;border-radius:12px;">
                <tr>
                  <td style="padding:14px 16px;width:42px;">
                    <div style="width:40px;height:40px;border-radius:999px;background:#ECEBFF;color:#4F46E5;text-align:center;font-size:13px;font-weight:700;line-height:40px;letter-spacing:0.03em;">{{.SenderInitials}}</div>
                  </td>
                  <td style="padding:14px 16px 14px 0;">
                    <div style="font-size:14px;font-weight:600;color:#0A2540;line-height:1.25;">{{.SenderName}}</div>
                    {{if .SenderRole}}<div style="font-family:ui-monospace,SFMono-Regular,Menlo,Consolas,monospace;font-size:12px;color:#6B7C93;margin-top:3px;">{{.SenderRole}}</div>{{end}}
                  </td>
                </tr>
              </table>
              {{end}}

              {{range .Paragraphs}}<p style="margin:0 0 16px;font-size:15.5px;line-height:1.62;color:#425466;">{{.}}</p>{{end}}

              <div style="text-align:center;margin:30px 0 14px;">
                <a href="{{.CTAURL}}" style="display:inline-block;background:#635BFF;color:#FFFFFF;text-decoration:none;border-radius:999px;padding:14px 24px;font-size:15px;font-weight:600;box-shadow:0 10px 24px rgba(99,91,255,0.28);">{{.CTALabel}} &rarr;</a>
                {{if .ExpiresLabel}}<div style="font-size:12.5px;color:#6B7C93;margin-top:12px;">Expires <span style="font-family:ui-monospace,SFMono-Regular,Menlo,Consolas,monospace;color:#0A2540;">{{.ExpiresLabel}}</span></div>{{end}}
              </div>

              <div style="margin:24px 0 8px;padding:14px 16px;background:#F6F8FC;border:1px dashed #CBD6E2;border-radius:10px;">
                <div style="font-size:10.5px;letter-spacing:0.1em;text-transform:uppercase;color:#6B7C93;margin-bottom:6px;">{{.FallbackLabel}}</div>
                <a href="{{.CTAURL}}" style="font-family:ui-monospace,SFMono-Regular,Menlo,Consolas,monospace;font-size:11.5px;line-height:1.5;color:#4F46E5;word-break:break-all;text-decoration:none;">{{.CTAURL}}</a>
              </div>

              {{if .Rows}}
              <div style="margin:32px 0 8px;border-top:1px solid #E6ECF4;padding-top:22px;">
                {{if .RowsTitle}}<div style="font-size:11px;letter-spacing:0.14em;text-transform:uppercase;color:#6B7C93;margin-bottom:12px;">{{.RowsTitle}}</div>{{end}}
                {{range .Rows}}
                <table role="presentation" width="100%" cellspacing="0" cellpadding="0" style="border-bottom:1px solid #E6ECF4;">
                  <tr>
                    <td style="width:34px;padding:10px 0;font-family:ui-monospace,SFMono-Regular,Menlo,Consolas,monospace;font-size:12px;color:#635BFF;vertical-align:top;">{{.Number}}</td>
                    <td style="padding:10px 0;">
                      <div style="font-size:14px;font-weight:600;color:#0A2540;margin-bottom:2px;">{{.Title}}</div>
                      <div style="font-size:13px;line-height:1.5;color:#6B7C93;">{{.Description}}</div>
                    </td>
                  </tr>
                </table>
                {{end}}
              </div>
              {{end}}

              {{if .SecurityBody}}
              <table role="presentation" width="100%" cellspacing="0" cellpadding="0" style="margin:28px 0 0;background:#F6F8FC;border:1px solid #E6ECF4;border-radius:10px;">
                <tr>
                  <td style="width:24px;padding:14px 0 14px 16px;color:#6B7C93;vertical-align:top;">&#10003;</td>
                  <td style="padding:14px 16px 14px 8px;font-size:12.5px;line-height:1.5;color:#6B7C93;">
                    {{if .SecurityTitle}}<strong style="color:#0A2540;">{{.SecurityTitle}}</strong> {{end}}{{.SecurityBody}}
                  </td>
                </tr>
              </table>
              {{end}}

              {{if .Signoff}}<div style="margin:32px 0 0;font-size:14.5px;color:#425466;">{{.Signoff}}{{if .SignoffName}}<div style="font-family:Georgia,'Times New Roman',serif;font-size:22px;color:#0A2540;margin-top:6px;line-height:1;">{{.SignoffName}}</div>{{end}}</div>{{end}}

              <div style="margin-top:36px;padding-top:18px;border-top:1px solid #E6ECF4;font-size:11.5px;line-height:1.6;color:#6B7C93;text-align:center;">
                <div style="font-family:Georgia,'Times New Roman',serif;font-size:15px;color:#0A2540;margin-bottom:4px;">{{.FooterBrand}}</div>
                {{if .FooterBody}}<div>{{.FooterBody}}</div>{{end}}
                {{if .DashboardURL}}<div style="margin-top:10px;"><a href="{{.DashboardURL}}" style="color:#425466;text-decoration:underline;text-decoration-color:#CBD6E2;text-underline-offset:2px;">Visit the dashboard</a></div>{{end}}
              </div>
            </td>
          </tr>
        </table>
      </td>
    </tr>
  </table>
</body>
</html>`))
