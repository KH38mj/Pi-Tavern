package webui

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"mime"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
)

// operatorCredentialHeader carries the per-process desktop operator credential.
const operatorCredentialHeader = "X-PT-Operator"

var (
	errOperatorOrigin     = errors.New("invalid operator origin")
	errOperatorCredential = errors.New("operator credential unavailable")
)

// DesktopOperator holds the process-local credential for the desktop window's
// top-level page. It is never serialized or embedded in a response body.
type DesktopOperator struct {
	origin string
	token  string
}

// NewDesktopOperator creates a credential bound to an exact loopback origin
// in canonical form: http://127.0.0.1:<nonzero port>.
func NewDesktopOperator(origin string) (*DesktopOperator, error) {
	if !validOperatorOrigin(origin) {
		return nil, errOperatorOrigin
	}
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return nil, errOperatorCredential
	}
	return &DesktopOperator{origin: origin, token: hex.EncodeToString(raw)}, nil
}

func validOperatorOrigin(origin string) bool {
	u, err := url.Parse(origin)
	if err != nil || u.Scheme != "http" || u.Opaque != "" || u.User != nil {
		return false
	}
	if u.Path != "" || u.RawPath != "" || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		return false
	}
	host, port, err := net.SplitHostPort(u.Host)
	if err != nil || host != "127.0.0.1" {
		return false
	}
	num, err := strconv.Atoi(port)
	if err != nil || num < 1 || num > 65535 || strconv.Itoa(num) != port {
		return false
	}
	return origin == "http://127.0.0.1:"+port
}

func operatorLoopback(remote string) bool {
	addrPort, err := netip.ParseAddrPort(remote)
	if err != nil || addrPort.Port() == 0 {
		return false
	}
	return addrPort.Addr().Unmap().IsLoopback()
}

// Allows reports whether r is a top-level same-origin desktop write carrying
// exactly one valid operator credential. Nil and zero receivers always deny.
func (o *DesktopOperator) Allows(r *http.Request) bool {
	return o.AllowsMethod(r, http.MethodPost, true)
}

// AllowsMethod checks the same top-level same-origin desktop operator guarantees
// for a specific HTTP method (POST, PUT, DELETE).
func (o *DesktopOperator) AllowsMethod(r *http.Request, method string, requireJSON bool) bool {
	if o == nil || r == nil || o.origin == "" || o.token == "" {
		return false
	}
	if r.Method != method || r.URL == nil {
		return false
	}
	hostport := strings.TrimPrefix(o.origin, "http://")
	if hostport == o.origin || r.Host != hostport {
		return false
	}
	origins := r.Header.Values("Origin")
	if len(origins) != 1 || origins[0] != o.origin {
		return false
	}
	sites := r.Header.Values("Sec-Fetch-Site")
	if len(sites) != 1 || sites[0] != "same-origin" {
		return false
	}
	if !operatorLoopback(r.RemoteAddr) {
		return false
	}
	if requireJSON {
		ctypes := r.Header.Values("Content-Type")
		if len(ctypes) != 1 {
			return false
		}
		mediaType, _, err := mime.ParseMediaType(ctypes[0])
		if err != nil || mediaType != "application/json" {
			return false
		}
	}
	creds := r.Header.Values(operatorCredentialHeader)
	if len(creds) != 1 || creds[0] == "" {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(creds[0]), []byte(o.token)) == 1
}

// Preload installs a one-shot channel on the main document only. Capture the
// native transport before page scripts run; never follow a redirect with the
// credential or expose a getter for it. The UI claims the channel at startup.
func (o *DesktopOperator) Preload() string {
	if o == nil || !validOperatorOrigin(o.origin) || len(o.token) != 64 {
		return ""
	}
	return `(()=>{
 if (window!==window.top || location.origin!=="` + o.origin + `" || location.pathname!=="/")return;
 const send=window.fetch.bind(window), url=location.origin+'/api/sessions/message-state';
 const key="` + o.token + `";
 const endpoint=location.origin;
 Object.defineProperty(window,'__ptClaimCatchup',{configurable:true,value:()=>{
  delete window.__ptClaimCatchup;
  const post=(path,body,signal)=>send(endpoint+path,{method:'POST',headers:{'Content-Type':'application/json','X-PT-Operator':key},body:JSON.stringify(body),signal,redirect:'error',credentials:'omit',cache:'no-store'});
  const allowedRoutePaths=new Set(['/api/routes','/api/routes/select','/api/routes/credentials','/api/routes/probe','/api/settings/models']);
  const allowedRouteMethods=new Set(['POST','PUT','DELETE']);
  const routeRequest=(path,method,body,signal)=>{
   const m=String(method||'POST').toUpperCase();
   if(!allowedRoutePaths.has(path)||!allowedRouteMethods.has(m))return Promise.reject(new Error('denied'));
   return send(endpoint+path,{method:m,headers:{'Content-Type':'application/json','X-PT-Operator':key},body:JSON.stringify(body===undefined?{}:body),signal,redirect:'error',credentials:'omit',cache:'no-store'});
  };
  const world=async body=>{
   const res=await post('/api/sessions/world',body);
   const value=await res.json();
   if(!res.ok)throw {status:res.status,code:value.error};
   return value;
  };
  const worldKnowledge=async body=>{
   const res=await post('/api/sessions/world/knowledge',body);
   const value=await res.json();
   if(!res.ok)throw {status:res.status,code:value.error};
   return value;
  };
  return {world,worldKnowledge,routeRequest,request:async body=>{const res=await post('/api/sessions/catchup',body);if(!res.ok)throw {status:res.status};return res.json()},stream:(body,signal)=>post('/api/chat/stream',body,signal)};
 }});
 Object.defineProperty(window,'__ptClaimMessageChannel',{configurable:true,value:()=>{
  delete window.__ptClaimMessageChannel;
  return body=>send(url,{method:'POST',headers:{'Content-Type':'application/json','X-PT-Operator':key},body,redirect:'error',credentials:'omit',cache:'no-store',keepalive:body.length<4096});
 }});
 })();`
}
