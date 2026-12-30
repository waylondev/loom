// 请求体构造：三种形状，一个判断点（ADR-138）。
//
// 在此之前请求体只有一条路——`--body` 原文。JSON 够用，但**上传类接口**（Jira/Confluence
// 附件、Nexus 构件、任何 multipart/form-data）在 CLI 侧就没有可用形态：boundary 要自己算，
// 手拼的 body 也发不出文件。于是 agent 对这些系统只能"看到命令、调不通"。
//
// 三条规矩决定了这里的形状：
//  1. 一个请求只有一个请求体：`--body` / `--form` / `--multipart` 两两互斥，同时给就报错——
//     静默取一个等于替 agent 决定发出去的是哪一份（ADR-126 同口径）。
//  2. 声明面是事实源：三种形态都出现在能力声明的 input schema 里（否则宿主按
//     additionalProperties:false 直接拒收，agent 连试都试不了）。
//  3. 不猜内容：文件按原字节读、名字取 basename、类型按扩展名嗅探（拿不到就是
//     application/octet-stream）；不转码、不压缩、不改文件名。
package main

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"mime"
	"mime/multipart"
	"net/textproto"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/waylondev/loom/sdk/types"
)

// multipartBodyLimit 是一次 multipart 请求体的硬上限（含所有文件）。
//
// 有上限的理由与 `--body -` 的 16 MiB 同构：整个 body 在进程内存里成形，没有上限就等于
// "agent 一次误调用可以把插件进程打到 OOM"。超限**报错**而不是截断——发半截文件换来的
// 对端 400 只会让根因离调用方更远（ADR-088）。
const (
	multipartBodyLimit = 64 << 20
	// boundary 长度固定：--dry-run 回的 body_bytes 才可与真实发送对得上（值本身每次不同，
	// 但字节数稳定）。32 个 hex 字符远低于 RFC 2046 的 70 字符上限。
	boundaryBytes = 16
)

// bodyShape 是构造完成后的请求体：字节、Content-Type、以及"它是什么形状"。
//
// contentType 为空表示"沿用既有规则"（`--content-type`，缺省 application/json）；
// form 与 multipart 自带 Content-Type，此时不接受调用方再给一个（boundary 与
// 编码方式由这里生成，两处各写一份必然对不上）。
type bodyShape struct {
	bytes       []byte
	contentType string
	kind        string // "" | "text" | "form" | "multipart"
}

// buildBody 决定这次请求的请求体（三种形态互斥，见文件头）。
//
// bodyText 是 `--body` 的原文（`-` 已在调用方换成标准输入内容）。
func buildBody(params map[string]any, bodyText string) (bodyShape, error) {
	form, ferr := objParam(params, "form")
	if ferr != nil {
		return bodyShape{}, ferr
	}
	parts, merr := objParam(params, "multipart")
	if merr != nil {
		return bodyShape{}, merr
	}
	hasForm, hasMP := len(form) > 0, len(parts) > 0

	// 互斥：一个请求只有一个请求体。
	if hasForm && hasMP {
		return bodyShape{}, types.E(types.ErrBadArgument,
			"--form 与 --multipart 不能同时给（一个请求只有一个请求体；文件+文本混发用 --multipart）")
	}
	if (hasForm || hasMP) && bodyText != "" {
		return bodyShape{}, types.E(types.ErrBadArgument,
			"--body 与 --form/--multipart 不能同时给（请只写一处）")
	}

	if ct, _ := params["content_type"].(string); ct != "" && (hasForm || hasMP) {
		return bodyShape{}, types.E(types.ErrBadArgument,
			"--form/--multipart 自己定 Content-Type（编码方式与 boundary 由插件生成），不要再给 --content-type")
	}

	switch {
	case hasMP:
		b, ct, err := renderMultipart(parts)
		if err != nil {
			return bodyShape{}, err
		}
		return bodyShape{bytes: b, contentType: ct, kind: "multipart"}, nil
	case hasForm:
		b, err := renderForm(form)
		if err != nil {
			return bodyShape{}, err
		}
		return bodyShape{bytes: b, contentType: "application/x-www-form-urlencoded", kind: "form"}, nil
	case bodyText != "":
		// 原文透传（ADR-088）：不重新编码、不补默认值。
		return bodyShape{bytes: []byte(bodyText), kind: "text"}, nil
	}
	return bodyShape{}, nil
}

// renderForm 把 {"k": v, "k2": [v1, v2]} 编成 application/x-www-form-urlencoded。
//
// 键按字典序（url.Values.Encode 的老规矩）：同一份入参每次得到同一串字节，agent 与
// 验收脚本才能对着 body_bytes 对账。
func renderForm(m map[string]any) ([]byte, error) {
	vals := url.Values{}
	for k, raw := range m {
		if k == "" {
			return nil, types.E(types.ErrBadArgument, "--form 里有空字段名")
		}
		list, err := flattenScalars(k, raw)
		if err != nil {
			return nil, err
		}
		for _, s := range list {
			vals.Add(k, s)
		}
	}
	return []byte(vals.Encode()), nil
}

// renderMultipart 把 {"note":"hi","upload":{"file":"/abs/a.png"}} 编成 multipart/form-data。
//
// 字段值形态只有三种：标量、标量数组（→ 同名多段）、{"file": "<路径>"}（可带
// filename / content_type）；数组里也可以混放文件对象（多附件同字段）。其余一律报错——尤其是拼错的键名（`fileName`），
// 静默忽略会让 agent 以为文件名生效了（ADR-136 的 fail-closed 同一条口径）。
func renderMultipart(m map[string]any) ([]byte, string, error) {
	buf := &bytes.Buffer{}
	w := multipart.NewWriter(buf)
	boundary := randomBoundary()
	if err := w.SetBoundary(boundary); err != nil {
		return nil, "", types.E(types.ErrGeneric, "生成 multipart boundary 失败: "+err.Error())
	}
	// 字段名排序：同样入参得到同样字节序列（boundary 除外），body_bytes 可对账。
	names := make([]string, 0, len(m))
	for k := range m {
		names = append(names, k)
	}
	sort.Strings(names)

	for _, name := range names {
		if name == "" {
			return nil, "", types.E(types.ErrBadArgument, "--multipart 里有空字段名")
		}
		raw := m[name]
		// 数组形态：逐个元素写段，**同名**。元素可以是标量也可以是 {"file": …}——
		// "多附件同字段"（attachments[] 这种）是真实接口的常态，只允许一个文件会逼着
		// 调用方自己拼 body，而 boundary 是拼不出来的（ADR-138 的起因）。
		if list, ok := raw.([]any); ok {
			for i, e := range list {
				if obj, isObj := e.(map[string]any); isObj {
					if err := writeFilePart(w, name, obj); err != nil {
						return nil, "", err
					}
					continue
				}
				s, serr := scalarString(e)
				if serr != nil {
					return nil, "", types.E(types.ErrBadArgument, fmt.Sprintf(
						"--multipart 字段 %q 的第 %d 个元素不接受 %T（只接受字符串/数字/布尔，或 {\"file\": \"<路径>\"}）",
						name, i+1, e))
				}
				if err := w.WriteField(name, s); err != nil {
					return nil, "", types.E(types.ErrGeneric, "写 multipart 字段失败: "+err.Error())
				}
			}
			continue
		}
		if obj, ok := raw.(map[string]any); ok {
			if err := writeFilePart(w, name, obj); err != nil {
				return nil, "", err
			}
			continue
		}
		list, err := flattenScalars(name, raw)
		if err != nil {
			return nil, "", err
		}
		for _, s := range list {
			if err := w.WriteField(name, s); err != nil {
				return nil, "", types.E(types.ErrGeneric, "写 multipart 字段失败: "+err.Error())
			}
		}
	}
	if err := w.Close(); err != nil {
		return nil, "", types.E(types.ErrGeneric, "收尾 multipart 失败: "+err.Error())
	}
	if buf.Len() > multipartBodyLimit {
		return nil, "", types.E(types.ErrBadArgument, fmt.Sprintf(
			"multipart 请求体超过 %d 字节上限（本次 %d 字节）；大文件请走目标系统的分片/直传入口，不要一次塞进一个请求",
			multipartBodyLimit, buf.Len()))
	}
	return buf.Bytes(), w.FormDataContentType(), nil
}

// writeFilePart 写一段文件 part。
func writeFilePart(w *multipart.Writer, name string, obj map[string]any) error {
	rawPath, _ := obj["file"].(string)
	if rawPath == "" {
		return types.E(types.ErrBadArgument, fmt.Sprintf(
			"--multipart 字段 %q 的对象形态必须给 \"file\": \"<本地路径>\"", name))
	}
	for k := range obj {
		switch k {
		case "file", "filename", "content_type":
		default:
			return types.E(types.ErrBadArgument, fmt.Sprintf(
				"--multipart 字段 %q 有不认识的键 %q（对象形态只认 file / filename / content_type）", name, k))
		}
	}
	info, err := os.Stat(rawPath)
	if err != nil {
		return types.E(types.ErrBadArgument, fmt.Sprintf(
			"--multipart 字段 %q 的文件不可用: %s（%s）", name, rawPath, err))
	}
	if info.IsDir() {
		return types.E(types.ErrBadArgument, fmt.Sprintf(
			"--multipart 字段 %q 给的是目录: %s（要传单个文件）", name, rawPath))
	}
	content, rerr := os.ReadFile(rawPath)
	if rerr != nil {
		return types.E(types.ErrBadArgument, fmt.Sprintf(
			"--multipart 字段 %q 读取失败: %s（%s）", name, rawPath, rerr))
	}
	filename, _ := obj["filename"].(string)
	if filename == "" {
		filename = filepath.Base(rawPath)
	}
	ctype, _ := obj["content_type"].(string)
	if ctype == "" {
		// 按扩展名嗅探；拿不到就是 octet-stream。不读文件前几个字节去猜：
		// 猜错的代价是"对端按错的类型解析"，而扩展名是调用方自己写的、可解释。
		if ct := mime.TypeByExtension(filepath.Ext(filename)); ct != "" {
			ctype = ct
		} else {
			ctype = "application/octet-stream"
		}
	}
	h := make(textproto.MIMEHeader)
	h.Set("Content-Disposition", fmt.Sprintf(`form-data; name="%s"; filename="%s"`,
		escapeQuotes(name), escapeQuotes(filename)))
	h.Set("Content-Type", ctype)
	pw, perr := w.CreatePart(h)
	if perr != nil {
		return types.E(types.ErrGeneric, "写 multipart 文件段失败: "+perr.Error())
	}
	if _, werr := pw.Write(content); werr != nil {
		return types.E(types.ErrGeneric, "写 multipart 文件内容失败: "+werr.Error())
	}
	return nil
}

// flattenScalars 把标量或标量数组摊平成字符串序列。
//
// 值的形态不对（对象、嵌套数组）时报错并点名是哪个字段：静默丢成空字符串会让对端
// 收到一个空值，而 agent 以为自己传了内容——这比直接失败更难查。
func flattenScalars(field string, raw any) ([]string, error) {
	if list, ok := raw.([]any); ok {
		out := make([]string, 0, len(list))
		for _, e := range list {
			s, err := scalarString(e)
			if err != nil {
				return nil, types.E(types.ErrBadArgument, fmt.Sprintf(
					"字段 %q 的值里含非标量元素（%s）：只接受字符串/数字/布尔", field, err))
			}
			out = append(out, s)
		}
		return out, nil
	}
	s, err := scalarString(raw)
	if err != nil {
		return nil, types.E(types.ErrBadArgument, fmt.Sprintf(
			"字段 %q 的值不接受 %T：只接受字符串/数字/布尔，或 {\"file\": \"<路径>\"} 形态", field, raw))
	}
	return []string{s}, nil
}

// randomBoundary 生成定长的 boundary（长度固定，body_bytes 才能对账）。
func randomBoundary() string {
	b := make([]byte, boundaryBytes)
	if _, err := rand.Read(b); err != nil {
		return "loomBoundary0123456789abcdef0123" // rand 不可用时选一个常量：格式合法即可
	}
	return "loom" + hex.EncodeToString(b)[:28]
}

// escapeQuotes 转义 Content-Disposition 参数里的引号与反斜杠（RFC 7578 §5.1 要求）。
func escapeQuotes(s string) string {
	s = strings.ReplaceAll(s, `\`, `\\`)
	return strings.ReplaceAll(s, `"`, `\"`)
}

// bodyKindLabel 给 `--dry-run` 用的一句话标签（预演要能看出"这次发的是哪一份"）。
func bodyKindLabel(kind string) string {
	switch kind {
	case "form":
		return "application/x-www-form-urlencoded"
	case "multipart":
		return "multipart/form-data"
	case "text":
		return "原文（--body）"
	}
	return ""
}
