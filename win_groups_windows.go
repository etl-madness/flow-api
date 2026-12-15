//go:build windows

package main

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
	"sync"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

const (
	logon32LogonNetwork    = 3
	logon32ProviderDefault = 0

	seGroupEnabled        = 0x00000004
	seGroupUseForDenyOnly = 0x00000010

	authzRMFlagNoAudit         = 0x1
	authzContextInfoGroupsSids = 2

	ufAccountDisable = 0x0002
	ufLockout        = 0x0010

	secpkgCredInbound    = 0x00000001
	securityNativeDrep   = 0x00000010
	secbufToken          = 2
	secbufferVersion     = 0
	ascReqAllocateMemory = 0x00000100
	ascReqConnection     = 0x00000800

	secEOK              = 0x00000000
	secIContinueNeeded  = 0x00090312
	secICompleteNeeded  = 0x00090313
	secICompleteAndCont = 0x00090314
)

var (
	modAdvapi32 = windows.NewLazySystemDLL("advapi32.dll")
	modAuthz    = windows.NewLazySystemDLL("authz.dll")
	modNetapi32 = windows.NewLazySystemDLL("netapi32.dll")
	modSecur32  = windows.NewLazySystemDLL("secur32.dll")

	procLogonUserW = modAdvapi32.NewProc("LogonUserW")

	procAuthzInitializeResourceManager   = modAuthz.NewProc("AuthzInitializeResourceManager")
	procAuthzInitializeContextFromSid    = modAuthz.NewProc("AuthzInitializeContextFromSid")
	procAuthzGetInformationFromContext   = modAuthz.NewProc("AuthzGetInformationFromContext")
	procAuthzFreeContext                 = modAuthz.NewProc("AuthzFreeContext")
	procAuthzFreeResourceManager         = modAuthz.NewProc("AuthzFreeResourceManager")

	procNetGetDCName     = modNetapi32.NewProc("NetGetDCName")
	procNetUserGetInfo   = modNetapi32.NewProc("NetUserGetInfo")
	procNetApiBufferFree = modNetapi32.NewProc("NetApiBufferFree")

	procAcquireCredentialsHandleW = modSecur32.NewProc("AcquireCredentialsHandleW")
	procAcceptSecurityContext     = modSecur32.NewProc("AcceptSecurityContext")
	procCompleteAuthToken         = modSecur32.NewProc("CompleteAuthToken")
	procQuerySecurityContextToken = modSecur32.NewProc("QuerySecurityContextToken")
	procDeleteSecurityContext     = modSecur32.NewProc("DeleteSecurityContext")
	procFreeCredentialsHandle     = modSecur32.NewProc("FreeCredentialsHandle")
	procFreeContextBuffer         = modSecur32.NewProc("FreeContextBuffer")
)

type userInfo1 struct {
	Name        *uint16
	Password    *uint16
	PasswordAge uint32
	Priv        uint32
	HomeDir     *uint16
	Comment     *uint16
	Flags       uint32
	ScriptPath  *uint16
}

type secHandle struct {
	dwLower uintptr
	dwUpper uintptr
}

type secBuffer struct {
	cbBuffer   uint32
	bufferType uint32
	pvBuffer   *byte
}

type secBufferDesc struct {
	ulVersion uint32
	cBuffers  uint32
	pBuffers  *secBuffer
}

type sspiPendingSession struct {
	cred      secHandle
	ctx       secHandle
	expiresAt time.Time
}

var (
	sspiPendingMu sync.Mutex
	sspiPending   = make(map[string]sspiPendingSession)
)

type windowsNativeADProvider struct{}

var singletonWindowsADProvider = &windowsNativeADProvider{}

func defaultPlatformADProvider() ADIdentityProvider {
	return singletonWindowsADProvider
}

func (p *windowsNativeADProvider) IsAvailable() bool {
	return true
}

func lookupGroupSidQualified(gid string) []string {
	sid, err := syscall.StringToSid(strings.TrimSpace(gid))
	if err != nil || sid == nil {
		return nil
	}
	account, domain, _, err := sid.LookupAccount("")
	if err != nil || strings.TrimSpace(account) == "" {
		return nil
	}
	account = strings.TrimSpace(account)
	domain = strings.TrimSpace(domain)
	if domain != "" {
		return []string{domain + `\` + account, account}
	}
	return []string{account}
}

func sidToQualifiedNamesWin(sid *windows.SID) []string {
	if sid == nil {
		return nil
	}
	account, domain, _, err := sid.LookupAccount("")
	if err != nil || strings.TrimSpace(account) == "" {
		return nil
	}
	account = strings.TrimSpace(account)
	domain = strings.TrimSpace(domain)
	if domain != "" {
		return []string{domain + `\` + account, account}
	}
	return []string{account}
}

func extractIdentityAndGroupsFromWindowsToken(tok windows.Token) (string, []string, error) {
	tu, err := tok.GetTokenUser()
	if err != nil {
		return "", nil, fmt.Errorf("GetTokenUser failed: %w", err)
	}
	account, domain, _, err := tu.User.Sid.LookupAccount("")
	if err != nil || strings.TrimSpace(account) == "" {
		return "", nil, fmt.Errorf("LookupAccount for token user failed: %w", err)
	}
	canonicalUser := strings.TrimSpace(account)
	if trimmedDom := strings.TrimSpace(domain); trimmedDom != "" {
		canonicalUser = trimmedDom + `\` + canonicalUser
	}

	tg, err := tok.GetTokenGroups()
	if err != nil {
		return canonicalUser, nil, nil
	}

	seen := make(map[string]struct{}, 32)
	groups := make([]string, 0, 32)
	addGroup := func(g string) {
		g = strings.TrimSpace(g)
		if g == "" {
			return
		}
		k := strings.ToLower(g)
		if _, ok := seen[k]; !ok {
			seen[k] = struct{}{}
			groups = append(groups, g)
		}
	}

	for _, sa := range tg.AllGroups() {
		if (sa.Attributes&seGroupEnabled) == 0 || (sa.Attributes&seGroupUseForDenyOnly) != 0 {
			continue
		}
		for _, q := range sidToQualifiedNamesWin(sa.Sid) {
			addGroup(q)
		}
	}

	return canonicalUser, groups, nil
}

func (p *windowsNativeADProvider) AuthenticatePassword(_ context.Context, principal, password string) (string, []string, error) {
	trimmed := strings.TrimSpace(principal)
	if trimmed == "" || password == "" {
		return "", nil, errors.New("Windows username and password are required")
	}

	var domain string
	userPart := trimmed
	if slashIdx := strings.IndexByte(trimmed, '\\'); slashIdx > 0 && slashIdx+1 < len(trimmed) {
		domain = strings.TrimSpace(trimmed[:slashIdx])
		userPart = strings.TrimSpace(trimmed[slashIdx+1:])
	} else if strings.Contains(trimmed, "@") {
		domain = ""
		userPart = trimmed
	} else {
		domain = strings.TrimSpace(os.Getenv("AD_DOMAIN"))
		if domain == "" {
			domain = strings.TrimSpace(os.Getenv("USERDNSDOMAIN"))
		}
		if domain == "" {
			domain = strings.TrimSpace(os.Getenv("USERDOMAIN"))
		}
	}

	userPtr, err := windows.UTF16PtrFromString(userPart)
	if err != nil {
		return "", nil, err
	}
	var domPtr *uint16
	if domain != "" {
		domPtr, err = windows.UTF16PtrFromString(domain)
		if err != nil {
			return "", nil, err
		}
	}
	passPtr, err := windows.UTF16PtrFromString(password)
	if err != nil {
		return "", nil, err
	}

	var tokHandle windows.Handle
	r1, _, callErr := procLogonUserW.Call(
		uintptr(unsafe.Pointer(userPtr)),
		uintptr(unsafe.Pointer(domPtr)),
		uintptr(unsafe.Pointer(passPtr)),
		uintptr(logon32LogonNetwork),
		uintptr(logon32ProviderDefault),
		uintptr(unsafe.Pointer(&tokHandle)),
	)
	if r1 == 0 || tokHandle == 0 {
		return "", nil, fmt.Errorf("Windows authentication failed for %q: %w", trimmed, callErr)
	}
	defer func() { _ = windows.CloseHandle(tokHandle) }()

	return extractIdentityAndGroupsFromWindowsToken(windows.Token(tokHandle))
}

func lookupPrincipalSIDWin(principal string) (*windows.SID, string, string, error) {
	candidates := []string{strings.TrimSpace(principal)}
	if !strings.Contains(principal, `\`) && !strings.Contains(principal, "@") {
		if adDom := strings.TrimSpace(os.Getenv("AD_DOMAIN")); adDom != "" {
			candidates = append([]string{adDom + `\` + strings.TrimSpace(principal)}, candidates...)
		}
	}

	var lastErr error
	for _, cand := range candidates {
		if cand == "" {
			continue
		}
		accPtr, err := windows.UTF16PtrFromString(cand)
		if err != nil {
			lastErr = err
			continue
		}
		var sidLen, domLen uint32
		var accType uint32
		_ = windows.LookupAccountName(nil, accPtr, nil, &sidLen, nil, &domLen, &accType)
		if sidLen == 0 {
			lastErr = ErrADAccountNotFound
			continue
		}
		sidBuf := make([]byte, sidLen)
		domBuf := make([]uint16, domLen)
		sidPtr := (*windows.SID)(unsafe.Pointer(&sidBuf[0]))
		var domOutPtr *uint16
		if len(domBuf) > 0 {
			domOutPtr = &domBuf[0]
		}
		if err := windows.LookupAccountName(nil, accPtr, sidPtr, &sidLen, domOutPtr, &domLen, &accType); err != nil {
			lastErr = err
			continue
		}
		account, domain, _, lookErr := sidPtr.LookupAccount("")
		if lookErr != nil {
			domain = windows.UTF16ToString(domBuf)
			_, short, _ := splitADPrincipal(cand)
			account = short
		}
		return sidPtr, strings.TrimSpace(domain), strings.TrimSpace(account), nil
	}
	if lastErr == nil {
		lastErr = ErrADAccountNotFound
	}
	return nil, "", "", fmt.Errorf("%w: %v", ErrADAccountNotFound, lastErr)
}

func verifyWindowsAccountActive(domain, shortUser string) error {
	if shortUser == "" {
		return nil
	}
	userPtr, err := windows.UTF16PtrFromString(shortUser)
	if err != nil {
		return nil
	}

	var serverPtr *uint16
	var dcBufPtr *byte
	if domain != "" && !strings.EqualFold(domain, os.Getenv("COMPUTERNAME")) {
		if domPtr, domErr := windows.UTF16PtrFromString(domain); domErr == nil {
			r1, _, _ := procNetGetDCName.Call(0, uintptr(unsafe.Pointer(domPtr)), uintptr(unsafe.Pointer(&dcBufPtr)))
			if r1 == 0 && dcBufPtr != nil {
				defer procNetApiBufferFree.Call(uintptr(unsafe.Pointer(dcBufPtr)))
				serverPtr = (*uint16)(unsafe.Pointer(dcBufPtr))
			}
		}
	}

	var infoPtr *userInfo1
	r1, _, _ := procNetUserGetInfo.Call(
		uintptr(unsafe.Pointer(serverPtr)),
		uintptr(unsafe.Pointer(userPtr)),
		1,
		uintptr(unsafe.Pointer(&infoPtr)),
	)
	if r1 != 0 || infoPtr == nil {
		return nil
	}
	defer procNetApiBufferFree.Call(uintptr(unsafe.Pointer(infoPtr)))

	if (infoPtr.Flags & ufAccountDisable) != 0 {
		return fmt.Errorf("%w: account %s\\%s is disabled", ErrADAccountDisabled, domain, shortUser)
	}
	if (infoPtr.Flags & ufLockout) != 0 {
		return fmt.Errorf("%w: account %s\\%s is locked out", ErrADAccountDisabled, domain, shortUser)
	}
	return nil
}

func resolveGroupsViaAuthzWin(userSID *windows.SID) ([]string, error) {
	var hRM uintptr
	r1, _, callErr := procAuthzInitializeResourceManager.Call(
		uintptr(authzRMFlagNoAudit),
		0, 0, 0, 0,
		uintptr(unsafe.Pointer(&hRM)),
	)
	if r1 == 0 || hRM == 0 {
		return nil, fmt.Errorf("AuthzInitializeResourceManager failed: %w", callErr)
	}
	defer procAuthzFreeResourceManager.Call(hRM)

	var hCtx uintptr
	r1, _, callErr = procAuthzInitializeContextFromSid.Call(
		0,
		uintptr(unsafe.Pointer(userSID)),
		hRM,
		0,
		0,
		0,
		uintptr(unsafe.Pointer(&hCtx)),
	)
	if r1 == 0 || hCtx == 0 {
		return nil, fmt.Errorf("AuthzInitializeContextFromSid failed: %w", callErr)
	}
	defer procAuthzFreeContext.Call(hCtx)

	var reqSize uint32
	_, _, _ = procAuthzGetInformationFromContext.Call(
		hCtx,
		uintptr(authzContextInfoGroupsSids),
		0,
		uintptr(unsafe.Pointer(&reqSize)),
		0,
	)
	if reqSize == 0 {
		return nil, nil
	}

	buf := make([]byte, reqSize)
	r1, _, callErr = procAuthzGetInformationFromContext.Call(
		hCtx,
		uintptr(authzContextInfoGroupsSids),
		uintptr(reqSize),
		uintptr(unsafe.Pointer(&reqSize)),
		uintptr(unsafe.Pointer(&buf[0])),
	)
	if r1 == 0 {
		return nil, fmt.Errorf("AuthzGetInformationFromContext failed: %w", callErr)
	}

	tg := (*windows.Tokengroups)(unsafe.Pointer(&buf[0]))
	seen := make(map[string]struct{}, 32)
	groups := make([]string, 0, 32)
	for _, sa := range tg.AllGroups() {
		if (sa.Attributes & seGroupUseForDenyOnly) != 0 {
			continue
		}
		for _, q := range sidToQualifiedNamesWin(sa.Sid) {
			k := strings.ToLower(q)
			if _, exists := seen[k]; !exists {
				seen[k] = struct{}{}
				groups = append(groups, q)
			}
		}
	}
	return groups, nil
}

func (p *windowsNativeADProvider) ResolveUserAndGroups(_ context.Context, principal string) (string, []string, error) {
	userSID, domain, account, err := lookupPrincipalSIDWin(principal)
	if err != nil {
		return "", nil, err
	}
	if err := verifyWindowsAccountActive(domain, account); err != nil {
		return "", nil, err
	}

	canonicalUser := account
	if domain != "" {
		canonicalUser = domain + `\` + account
	}

	groups, authzErr := resolveGroupsViaAuthzWin(userSID)
	if authzErr != nil {
		// Fallback to stdlib local group lookup if Authz context requires SeAuditPrivilege/S4U in restricted sandboxes
		_, fallbackGroups := resolveWindowsUserAndGroups(canonicalUser, nil, false)
		return canonicalUser, fallbackGroups, nil
	}
	return canonicalUser, groups, nil
}

func cleanupSSPIPendingLocked(now time.Time) {
	for k, s := range sspiPending {
		if now.After(s.expiresAt) {
			procDeleteSecurityContext.Call(uintptr(unsafe.Pointer(&s.ctx)))
			procFreeCredentialsHandle.Call(uintptr(unsafe.Pointer(&s.cred)))
			delete(sspiPending, k)
		}
	}
}

func (p *windowsNativeADProvider) AuthenticateNegotiate(r *http.Request, spnegoB64 string) (string, []string, string, error) {
	inBytes, err := base64.StdEncoding.DecodeString(strings.TrimSpace(spnegoB64))
	if err != nil || len(inBytes) == 0 {
		return "", nil, "", errors.New("invalid base64 Negotiate token")
	}

	connKey := ""
	if r != nil {
		connKey = r.RemoteAddr
	}

	now := time.Now()
	var credHandle secHandle
	var prevCtx secHandle
	hasPrev := false

	sspiPendingMu.Lock()
	cleanupSSPIPendingLocked(now)
	if connKey != "" {
		if pending, ok := sspiPending[connKey]; ok {
			credHandle = pending.cred
			prevCtx = pending.ctx
			hasPrev = true
			delete(sspiPending, connKey)
		}
	}
	sspiPendingMu.Unlock()

	if !hasPrev {
		pkgPtr, _ := windows.UTF16PtrFromString("Negotiate")
		var expiry int64
		rc, _, _ := procAcquireCredentialsHandleW.Call(
			0,
			uintptr(unsafe.Pointer(pkgPtr)),
			uintptr(secpkgCredInbound),
			0, 0, 0, 0,
			uintptr(unsafe.Pointer(&credHandle)),
			uintptr(unsafe.Pointer(&expiry)),
		)
		if rc != secEOK {
			return "", nil, "", fmt.Errorf("SSPI AcquireCredentialsHandleW failed (0x%x)", rc)
		}
	}

	inBuf := secBuffer{
		cbBuffer:   uint32(len(inBytes)),
		bufferType: secbufToken,
		pvBuffer:   &inBytes[0],
	}
	inDesc := secBufferDesc{
		ulVersion: secbufferVersion,
		cBuffers:  1,
		pBuffers:  &inBuf,
	}

	var outBuf secBuffer
	outBuf.bufferType = secbufToken
	outDesc := secBufferDesc{
		ulVersion: secbufferVersion,
		cBuffers:  1,
		pBuffers:  &outBuf,
	}

	var newCtx secHandle
	var prevCtxPtr uintptr
	if hasPrev {
		newCtx = prevCtx
		prevCtxPtr = uintptr(unsafe.Pointer(&prevCtx))
	}
	var ctxAttrs uint32
	var expiry int64

	rc, _, _ := procAcceptSecurityContext.Call(
		uintptr(unsafe.Pointer(&credHandle)),
		prevCtxPtr,
		uintptr(unsafe.Pointer(&inDesc)),
		uintptr(ascReqConnection|ascReqAllocateMemory),
		uintptr(securityNativeDrep),
		uintptr(unsafe.Pointer(&newCtx)),
		uintptr(unsafe.Pointer(&outDesc)),
		uintptr(unsafe.Pointer(&ctxAttrs)),
		uintptr(unsafe.Pointer(&expiry)),
	)

	var respTokenB64 string
	if outBuf.pvBuffer != nil && outBuf.cbBuffer > 0 {
		outSlice := unsafe.Slice(outBuf.pvBuffer, outBuf.cbBuffer)
		respTokenB64 = base64.StdEncoding.EncodeToString(outSlice)
		procFreeContextBuffer.Call(uintptr(unsafe.Pointer(outBuf.pvBuffer)))
	}

	if rc == secICompleteNeeded || rc == secICompleteAndCont {
		procCompleteAuthToken.Call(uintptr(unsafe.Pointer(&newCtx)), uintptr(unsafe.Pointer(&outDesc)))
	}

	if rc == secIContinueNeeded || rc == secICompleteAndCont {
		if connKey != "" {
			sspiPendingMu.Lock()
			if len(sspiPending) < 1024 {
				sspiPending[connKey] = sspiPendingSession{
					cred:      credHandle,
					ctx:       newCtx,
					expiresAt: now.Add(30 * time.Second),
				}
			} else {
				procDeleteSecurityContext.Call(uintptr(unsafe.Pointer(&newCtx)))
				procFreeCredentialsHandle.Call(uintptr(unsafe.Pointer(&credHandle)))
			}
			sspiPendingMu.Unlock()
		} else {
			procDeleteSecurityContext.Call(uintptr(unsafe.Pointer(&newCtx)))
			procFreeCredentialsHandle.Call(uintptr(unsafe.Pointer(&credHandle)))
		}
		return "", nil, respTokenB64, errors.New("SSPI Negotiate challenge continuation required")
	}

	defer func() {
		procDeleteSecurityContext.Call(uintptr(unsafe.Pointer(&newCtx)))
		procFreeCredentialsHandle.Call(uintptr(unsafe.Pointer(&credHandle)))
	}()

	if rc != secEOK && rc != secICompleteNeeded {
		return "", nil, respTokenB64, fmt.Errorf("SSPI AcceptSecurityContext rejected token (0x%x)", rc)
	}

	var tokHandle windows.Handle
	qRC, _, _ := procQuerySecurityContextToken.Call(
		uintptr(unsafe.Pointer(&newCtx)),
		uintptr(unsafe.Pointer(&tokHandle)),
	)
	if qRC != secEOK || tokHandle == 0 {
		return "", nil, respTokenB64, fmt.Errorf("SSPI QuerySecurityContextToken failed (0x%x)", qRC)
	}
	defer func() { _ = windows.CloseHandle(tokHandle) }()

	canonicalUser, groups, tokErr := extractIdentityAndGroupsFromWindowsToken(windows.Token(tokHandle))
	if tokErr != nil {
		return "", nil, respTokenB64, tokErr
	}
	return canonicalUser, groups, respTokenB64, nil
}
