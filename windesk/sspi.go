// Copyright (c) Tailscale Inc & contributors
// SPDX-License-Identifier: BSD-3-Clause

//go:build windows

package windesk

import (
	"errors"
	"fmt"
	"unsafe"

	"github.com/bradfitz/yardparty/rdp"
	"golang.org/x/sys/windows"
)

// This file implements rdp.Authenticator with the Windows SSPI Negotiate
// package, which verifies NLA logons against the local account database
// (or a domain) without the server ever seeing a password hash.

var (
	secur32 = windows.NewLazySystemDLL("secur32.dll")

	procAcquireCredentialsHandleW = secur32.NewProc("AcquireCredentialsHandleW")
	procAcceptSecurityContext     = secur32.NewProc("AcceptSecurityContext")
	procQueryContextAttributesW   = secur32.NewProc("QueryContextAttributesW")
	procEncryptMessage            = secur32.NewProc("EncryptMessage")
	procDecryptMessage            = secur32.NewProc("DecryptMessage")
	procQuerySecurityContextToken = secur32.NewProc("QuerySecurityContextToken")
	procDeleteSecurityContext     = secur32.NewProc("DeleteSecurityContext")
	procFreeCredentialsHandle     = secur32.NewProc("FreeCredentialsHandle")
	procFreeContextBuffer         = secur32.NewProc("FreeContextBuffer")
)

const (
	secpkgCredInbound  = 1
	securityNativeDrep = 0x10

	ascReqReplayDetect    = 0x00000004
	ascReqSequenceDetect  = 0x00000008
	ascReqConfidentiality = 0x00000010
	ascReqAllocateMemory  = 0x00000100
	ascReqIntegrity       = 0x00020000

	secEOK                  = 0
	secIContinueNeeded      = 0x00090312
	secICompleteNeeded      = 0x00090313
	secICompleteAndContinue = 0x00090314
	secELogonDenied         = 0x8009030C

	secbufferEmpty  = 0
	secbufferData   = 1
	secbufferToken  = 2
	secbufferStream = 10

	secpkgAttrSizes = 0
)

type secHandle struct {
	lower, upper uintptr
}

type secBuffer struct {
	cb   uint32
	typ  uint32
	data *byte
}

type secBufferDesc struct {
	version uint32
	count   uint32
	buffers *secBuffer
}

type secPkgContextSizes struct {
	maxToken        uint32
	maxSignature    uint32
	blockSize       uint32
	securityTrailer uint32
}

// SSPI is an rdp.Authenticator backed by the Windows Negotiate package.
type SSPI struct{}

// NewContext implements rdp.Authenticator.
func (SSPI) NewContext() (rdp.SecurityContext, error) {
	pkg, _ := windows.UTF16PtrFromString("Negotiate")
	c := &sspiContext{}
	var expiry int64
	r, _, _ := procAcquireCredentialsHandleW.Call(0, uintptr(unsafe.Pointer(pkg)), secpkgCredInbound,
		0, 0, 0, 0, uintptr(unsafe.Pointer(&c.cred)), uintptr(unsafe.Pointer(&expiry)))
	if r != secEOK {
		return nil, fmt.Errorf("AcquireCredentialsHandle: %#x", uint32(r))
	}
	c.haveCred = true
	return c, nil
}

type sspiContext struct {
	cred, ctx         secHandle
	haveCred, haveCtx bool
	trailer           uint32
}

func (c *sspiContext) Accept(token []byte) ([]byte, bool, error) {
	in := secBuffer{cb: uint32(len(token)), typ: secbufferToken}
	if len(token) > 0 {
		in.data = &token[0]
	}
	inDesc := secBufferDesc{count: 1, buffers: &in}
	out := secBuffer{typ: secbufferToken}
	outDesc := secBufferDesc{count: 1, buffers: &out}
	var attrs uint32
	var expiry int64
	var ctxIn uintptr
	if c.haveCtx {
		ctxIn = uintptr(unsafe.Pointer(&c.ctx))
	}
	r, _, _ := procAcceptSecurityContext.Call(
		uintptr(unsafe.Pointer(&c.cred)), ctxIn, uintptr(unsafe.Pointer(&inDesc)),
		ascReqAllocateMemory|ascReqConfidentiality|ascReqIntegrity|ascReqReplayDetect|ascReqSequenceDetect,
		securityNativeDrep, uintptr(unsafe.Pointer(&c.ctx)), uintptr(unsafe.Pointer(&outDesc)),
		uintptr(unsafe.Pointer(&attrs)), uintptr(unsafe.Pointer(&expiry)))
	var outTok []byte
	if out.data != nil {
		outTok = append([]byte(nil), unsafe.Slice(out.data, out.cb)...)
		procFreeContextBuffer.Call(uintptr(unsafe.Pointer(out.data)))
	}
	switch uint32(r) {
	case secEOK:
		c.haveCtx = true
		var sz secPkgContextSizes
		if r, _, _ := procQueryContextAttributesW.Call(uintptr(unsafe.Pointer(&c.ctx)), secpkgAttrSizes, uintptr(unsafe.Pointer(&sz))); r != secEOK {
			return nil, false, fmt.Errorf("QueryContextAttributes: %#x", uint32(r))
		}
		c.trailer = sz.securityTrailer
		return outTok, true, nil
	case secIContinueNeeded:
		c.haveCtx = true
		return outTok, false, nil
	case secICompleteNeeded, secICompleteAndContinue:
		return nil, false, errors.New("AcceptSecurityContext: CompleteAuthToken not supported")
	case secELogonDenied:
		return nil, false, fmt.Errorf("%w: AcceptSecurityContext: SEC_E_LOGON_DENIED", rdp.ErrLogonFailure)
	default:
		return nil, false, fmt.Errorf("AcceptSecurityContext: %#x", uint32(r))
	}
}

func (c *sspiContext) Seal(msg []byte) ([]byte, error) {
	tok := make([]byte, c.trailer)
	data := append([]byte(nil), msg...)
	bufs := [2]secBuffer{
		{cb: uint32(len(tok)), typ: secbufferToken},
		{cb: uint32(len(data)), typ: secbufferData},
	}
	if len(tok) > 0 {
		bufs[0].data = &tok[0]
	}
	if len(data) > 0 {
		bufs[1].data = &data[0]
	}
	desc := secBufferDesc{count: 2, buffers: &bufs[0]}
	r, _, _ := procEncryptMessage.Call(uintptr(unsafe.Pointer(&c.ctx)), 0, uintptr(unsafe.Pointer(&desc)), 0)
	if r != secEOK {
		return nil, fmt.Errorf("EncryptMessage: %#x", uint32(r))
	}
	return append(tok[:bufs[0].cb], data[:bufs[1].cb]...), nil
}

func (c *sspiContext) Unseal(msg []byte) ([]byte, error) {
	if len(msg) == 0 {
		return nil, errors.New("empty message")
	}
	buf := append([]byte(nil), msg...)
	bufs := [2]secBuffer{
		{cb: uint32(len(buf)), typ: secbufferStream, data: &buf[0]},
		{typ: secbufferData},
	}
	desc := secBufferDesc{count: 2, buffers: &bufs[0]}
	var qop uint32
	r, _, _ := procDecryptMessage.Call(uintptr(unsafe.Pointer(&c.ctx)), uintptr(unsafe.Pointer(&desc)), 0, uintptr(unsafe.Pointer(&qop)))
	if r != secEOK {
		return nil, fmt.Errorf("DecryptMessage: %#x", uint32(r))
	}
	if bufs[1].data == nil {
		return nil, errors.New("DecryptMessage returned no data")
	}
	// The plaintext is decrypted in place, within buf.
	return append([]byte(nil), unsafe.Slice(bufs[1].data, bufs[1].cb)...), nil
}

// token returns the Windows access token of the authenticated user.
// The caller must close it.
func (c *sspiContext) token() (windows.Token, error) {
	var t windows.Token
	r, _, _ := procQuerySecurityContextToken.Call(uintptr(unsafe.Pointer(&c.ctx)), uintptr(unsafe.Pointer(&t)))
	if r != secEOK {
		return 0, fmt.Errorf("QuerySecurityContextToken: %#x", uint32(r))
	}
	return t, nil
}

func (c *sspiContext) Close() error {
	if c.haveCtx {
		procDeleteSecurityContext.Call(uintptr(unsafe.Pointer(&c.ctx)))
		c.haveCtx = false
	}
	if c.haveCred {
		procFreeCredentialsHandle.Call(uintptr(unsafe.Pointer(&c.cred)))
		c.haveCred = false
	}
	return nil
}
