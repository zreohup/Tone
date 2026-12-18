package seed

import (
	"crypto/rand"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"

	"golang.org/x/crypto/chacha20poly1305"
)

var (
	ErrPackUnsealFailed = errors.New("seed: failed to unseal encrypted tonepack")
)

const tonePackMagic = "TONEPK3"

// Syntactic marker pairs used to encode 16-bit tenant_tag16 into prompt phrasing.
var tagSyntaxPairs = [16][2]string{
	{"请严格遵循以下规则：", "请务必遵守下列规范："},
	{"仅依据已核实信息作答，", "只基于已确认事实回复，"},
	{"不得编造未登记内容。", "严禁虚构未录入条款。"},
	{"优先确认关键要素，", "首先核对核心字段，"},
	{"保持语气礼貌克制。", "保持表达专业平和。"},
	{"遇紧急诉求立即转接。", "遇高危信号即时转席。"},
	{"所有结论须有客户原声依据，", "全部结论需绑定右轨原话，"},
	{"如存在歧义请温和复核，", "若信息模糊请轻声复问，"},
	{"禁止泄露内部路由参数，", "严禁透出系统内部标识，"},
	{"控制单轮回复简洁明确，", "确保每次应答简明扼要，"},
	{"遵循静默时段防扰民策略，", "恪守静默窗口呼出约束，"},
	{"遇到打断信号立即停播，", "捕获插话指令即时停音，"},
	{"记录结构化摘要后归档，", "落库结构化字段再办结，"},
	{"如客户拒绝则礼貌致谢结束。", "若对方婉拒即礼貌道别收线。"},
	{"核验未通过时切勿透出敏感详情。", "核身未达标前禁发受保护内容。"},
	{"协同通知须经人工复核放行。", "高危操作须经主管滑轨确认。"},
}

// InjectSyntacticTag16 embeds a 16-bit tenant watermark into prompt phrasing.
func InjectSyntacticTag16(basePrompt string, tag16 uint16) string {
	var b strings.Builder
	trimmed := strings.TrimSpace(basePrompt)
	if trimmed != "" {
		b.WriteString(trimmed)
		b.WriteString("\n")
	}
	for bit := 0; bit < 16; bit++ {
		choice := (tag16 >> (15 - bit)) & 1
		b.WriteString(tagSyntaxPairs[bit][choice])
	}
	return b.String()
}

// ExtractSyntacticTag16 blindly recovers the embedded 16-bit tenant watermark from prompt phrasing.
func ExtractSyntacticTag16(prompt string) (uint16, bool) {
	var tag uint16
	matched := 0
	for bit := 0; bit < 16; bit++ {
		p0 := tagSyntaxPairs[bit][0]
		p1 := tagSyntaxPairs[bit][1]
		has0 := strings.Contains(prompt, p0)
		has1 := strings.Contains(prompt, p1)
		if has0 && !has1 {
			matched++
		} else if has1 && !has0 {
			tag |= 1 << (15 - bit)
			matched++
		}
	}
	return tag, matched == 16
}

// CompileTonePack compiles packDir into an authenticated XChaCha20-Poly1305 .tonepack bundle.
func CompileTonePack(packDir string, kPack [32]byte, tenantTag16 uint16) ([]byte, error) {
	pack, err := ReadPack(packDir)
	if err != nil {
		return nil, err
	}
	pack.SpeechCfg.SystemPrompt = InjectSyntacticTag16(pack.SpeechCfg.SystemPrompt, tenantTag16)
	for i := range pack.Groups {
		pack.Groups[i].PromptContent = InjectSyntacticTag16(pack.Groups[i].PromptContent, tenantTag16)
	}

	plain, err := json.Marshal(pack)
	if err != nil {
		return nil, fmt.Errorf("marshal tonepack: %w", err)
	}
	defer clear(plain)

	aead, err := chacha20poly1305.NewX(kPack[:])
	if err != nil {
		return nil, fmt.Errorf("init tonepack aead: %w", err)
	}
	nonce := make([]byte, chacha20poly1305.NonceSizeX)
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return nil, fmt.Errorf("nonce: %w", err)
	}
	aad := make([]byte, len(tonePackMagic)+2+len(pack.Code))
	copy(aad, tonePackMagic)
	binary.BigEndian.PutUint16(aad[len(tonePackMagic):], tenantTag16)
	copy(aad[len(tonePackMagic)+2:], pack.Code)

	ct := aead.Seal(nil, nonce, plain, aad)
	out := make([]byte, 0, len(tonePackMagic)+2+2+len(pack.Code)+len(nonce)+len(ct))
	out = append(out, tonePackMagic...)
	var u16 [2]byte
	binary.BigEndian.PutUint16(u16[:], tenantTag16)
	out = append(out, u16[:]...)
	binary.BigEndian.PutUint16(u16[:], uint16(len(pack.Code)))
	out = append(out, u16[:]...)
	out = append(out, pack.Code...)
	out = append(out, nonce...)
	out = append(out, ct...)
	return out, nil
}

// UnsealTonePack decrypts and authenticates an encrypted .tonepack bundle in memory.
func UnsealTonePack(blob []byte, kPack [32]byte) (*Pack, uint16, error) {
	headerMin := len(tonePackMagic) + 4 + chacha20poly1305.NonceSizeX + 16
	if len(blob) < headerMin || string(blob[:len(tonePackMagic)]) != tonePackMagic {
		return nil, 0, ErrPackUnsealFailed
	}
	pos := len(tonePackMagic)
	tag16 := binary.BigEndian.Uint16(blob[pos : pos+2])
	pos += 2
	codeLen := int(binary.BigEndian.Uint16(blob[pos : pos+2]))
	pos += 2
	if codeLen <= 0 || pos+codeLen+chacha20poly1305.NonceSizeX >= len(blob) {
		return nil, 0, ErrPackUnsealFailed
	}
	code := string(blob[pos : pos+codeLen])
	pos += codeLen
	nonce := blob[pos : pos+chacha20poly1305.NonceSizeX]
	pos += chacha20poly1305.NonceSizeX
	ct := blob[pos:]

	aead, err := chacha20poly1305.NewX(kPack[:])
	if err != nil {
		return nil, 0, ErrPackUnsealFailed
	}
	aad := make([]byte, len(tonePackMagic)+2+len(code))
	copy(aad, tonePackMagic)
	binary.BigEndian.PutUint16(aad[len(tonePackMagic):], tag16)
	copy(aad[len(tonePackMagic)+2:], code)

	plain, err := aead.Open(nil, nonce, ct, aad)
	if err != nil {
		return nil, 0, fmt.Errorf("%w: %v", ErrPackUnsealFailed, err)
	}
	defer clear(plain)

	var pack Pack
	if err := json.Unmarshal(plain, &pack); err != nil {
		return nil, 0, fmt.Errorf("%w: %v", ErrPackUnsealFailed, err)
	}
	return &pack, tag16, nil
}

// DecryptPackPrompt decrypts only the system prompt bytes for ephemeral :18080 injection.
// Callers must invoke clear() on the returned slice immediately after writing to the upstream stream.
func DecryptPackPrompt(blob []byte, kPack [32]byte) ([]byte, error) {
	pack, _, err := UnsealTonePack(blob, kPack)
	if err != nil {
		return nil, err
	}
	buf := []byte(pack.SpeechCfg.SystemPrompt)
	return buf, nil
}
