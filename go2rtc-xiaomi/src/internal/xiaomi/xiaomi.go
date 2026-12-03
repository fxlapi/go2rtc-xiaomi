package xiaomi

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/AlexxIT/go2rtc/internal/api"
	"github.com/AlexxIT/go2rtc/internal/app"
	"github.com/AlexxIT/go2rtc/internal/streams"
	"github.com/AlexxIT/go2rtc/pkg/core"
	"github.com/AlexxIT/go2rtc/pkg/xiaomi"
	"github.com/AlexxIT/go2rtc/pkg/xiaomi/crypto"
	"github.com/AlexxIT/go2rtc/pkg/xiaomi/miio"
	"github.com/AlexxIT/go2rtc/pkg/xiaomi/miss"
	"github.com/rs/zerolog"
	"sort"
)

// tokenEncPrefix marks an encrypted Mi Home pass token stored in the config.
// The AES-256-GCM key lives in a separate hidden file next to the config
// (never inside the config itself), so a config file that is shared, backed
// up or pasted for support does not leak the account token. Plaintext tokens
// from older versions keep working and are re-encrypted on next login.
const tokenEncPrefix = "ENC:"

func tokenKeyPath() string {
	if app.ConfigPath == "" {
		return ""
	}
	return filepath.Join(filepath.Dir(app.ConfigPath), ".xiaomi_key")
}

func loadTokenKey() ([]byte, error) {
	p := tokenKeyPath()
	if p == "" {
		return nil, errors.New("xiaomi: config path unknown, can't load token key")
	}
	if key, err := os.ReadFile(p); err == nil && len(key) == 32 {
		return key, nil
	}
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		return nil, err
	}
	if err := os.WriteFile(p, key, 0600); err != nil {
		return nil, err
	}
	return key, nil
}

func encryptToken(plain string) (string, error) {
	key, err := loadTokenKey()
	if err != nil {
		return "", err
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return "", err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", err
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return "", err
	}
	sealed := gcm.Seal(nonce, nonce, []byte(plain), nil)
	return tokenEncPrefix + base64.StdEncoding.EncodeToString(sealed), nil
}

func decryptToken(stored string) (string, error) {
	data, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(stored, tokenEncPrefix))
	if err != nil {
		return "", err
	}
	key, err := loadTokenKey()
	if err != nil {
		return "", err
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return "", err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", err
	}
	plain, err := gcm.Open(nil, data[:gcm.NonceSize()], data[gcm.NonceSize():], nil)
	if err != nil {
		return "", err
	}
	return string(plain), nil
}

func Init() {
	var v struct {
		Cfg map[string]string `yaml:"xiaomi"`
	}
	app.LoadConfig(&v)

	// Decrypt tokens stored in encrypted form; plaintext tokens from older
	// versions keep working as-is.
	if v.Cfg != nil {
		for userID, stored := range v.Cfg {
			if !strings.HasPrefix(stored, tokenEncPrefix) {
				continue
			}
			plain, err := decryptToken(stored)
			if err != nil {
				log.Warn().Err(err).Msg("[xiaomi] failed to decrypt stored token")
				continue
			}
			v.Cfg[userID] = plain
		}
	}

	tokens = v.Cfg

	log = app.GetLogger("xiaomi")

	// Upgrade plaintext tokens to encrypted storage on startup so existing
	// users don't need to log in again.
	for userID, stored := range tokens {
		if stored == "" || strings.HasPrefix(stored, tokenEncPrefix) {
			continue
		}
		enc, err := encryptToken(stored)
		if err != nil {
			log.Warn().Err(err).Msg("[xiaomi] token encryption upgrade failed")
			continue
		}
		if err := app.PatchConfig([]string{"xiaomi", userID}, enc); err != nil {
			log.Warn().Err(err).Msg("[xiaomi] token encryption upgrade write failed")
			continue
		}
		log.Info().Msg("[xiaomi] stored token upgraded to encrypted form")
	}

	streams.HandleFunc("xiaomi", dialCamera)

	api.HandleFunc("api/xiaomi", apiXiaomi)
	api.HandleFunc("api/xiaomi/command", apiCommand)
	api.HandleFunc("api/xiaomi/sync", apiSync)
	api.HandleFunc("api/xiaomi/stream", apiStream)

	// 账号自动接管：登录后自动接入所有摄像头，并周期校正 IP。
	InitAuto()
}

var log zerolog.Logger

var tokens map[string]string
var clouds map[string]*xiaomi.Cloud
var cloudsMu sync.Mutex

// missMux shares one MISS connection across both lenses of a dual-channel
// camera (PR #2688). One mux per camera, cached by user:region:did.
type missMux interface {
	Open(rawURL string) (core.Producer, error)
	Closed() bool
	Close() error
}

type camera struct {
	mu  sync.Mutex
	mux missMux
}

var (
	cameras   = map[string]*camera{}
	camerasMu sync.Mutex

	resolveCameraURL = getCameraURL
	dialDirect       = xiaomi.Dial

	openMissMux = func(rawURL string) (missMux, error) {
		client, err := miss.NewClient(rawURL)
		if err != nil {
			return nil, err
		}
		return miss.NewMux(client), nil
	}
)

func getCamera(key string) *camera {
	camerasMu.Lock()
	defer camerasMu.Unlock()
	if cam := cameras[key]; cam != nil {
		return cam
	}
	cam := &camera{}
	cameras[key] = cam
	return cam
}

func cameraKey(u *url.URL) string {
	key := u.Host
	if did := u.Query().Get("did"); did != "" {
		key = did
	}
	if u.User != nil {
		region, _ := u.User.Password()
		return u.User.Username() + ":" + region + ":" + key
	}
	return u.Host + "|" + key
}

func resolveURL(u *url.URL, rawURL string) (string, error) {
	if u.User == nil {
		return rawURL, nil
	}
	cameraURL := *u
	return resolveCameraURL(&cameraURL)
}

// dialCamera opens either a standalone legacy/dafang client or a shared MISS
// mux for the camera's MISS-capable vendor. The two lenses of the same camera
// reuse one mux (one connection slot) instead of opening a second connection.
func dialCamera(rawURL string) (core.Producer, error) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return nil, err
	}

	model := u.Query().Get("model")
	if xiaomi.IsLegacy(model) || model == miss.ModelDafang || model == miss.ModelXiaofang {
		if rawURL, err = resolveURL(u, rawURL); err != nil {
			return nil, err
		}
		log.Debug().Msgf("xiaomi: dial legacy %s", rawURL)
		return dialDirect(rawURL)
	}

	if _, err = miss.ParseChannel(u.Query().Get("channel")); err != nil {
		return nil, err
	}

	cam := getCamera(cameraKey(u))
	cam.mu.Lock()
	defer cam.mu.Unlock()

	if cam.mux != nil && !cam.mux.Closed() {
		prod, err := cam.mux.Open(rawURL)
		if err == nil {
			return prod, nil
		}
		if !cam.mux.Closed() {
			return nil, err
		}
		cam.mux = nil
	}

	cacheKey := cameraKey(u)

	var dialFresh func() (core.Producer, error)
	dialFresh = func() (core.Producer, error) {
		freshURL, err := resolveURL(u, rawURL)
		if err != nil {
			return nil, err
		}
		log.Debug().Msgf("xiaomi: dial miss %s", freshURL)

		if !strings.Contains(freshURL, "vendor") {
			return dialDirect(freshURL)
		}

		mux, err := openMissMux(freshURL)
		if err != nil {
			return nil, err
		}
		prod, err := mux.Open(freshURL)
		if err != nil {
			_ = mux.Close()
			return nil, err
		}
		cam.mux = mux
		return prod, nil
	}

	prod, err := dialFresh()
	if isMissAuthErr(err) {
		// Device rejected the auth handshake, most likely because the cached
		// sign/key went stale after the device reconnected. Drop the cached
		// credentials and retry once with a fresh pair from the cloud, instead
		// of staying broken until the addon is restarted manually.
		dropMissCred(cacheKey)
		cam.mux = nil
		log.Warn().Err(err).Msg("[xiaomi] miss auth rejected; dropping cached credentials and retrying")
		prod, err = dialFresh()
	}
	return prod, err
}

// missCredTTL bounds how long cached MISS credentials stay valid in memory.
// Camera session keys/signs can go stale after the device reconnects or its
// cloud session refreshes; re-fetching them periodically avoids relying on an
// old credential that the device will reject at auth time.
const missCredTTL = 6 * time.Hour

// missCred caches MISS authentication credentials so the second channel of a
// dual-channel camera can skip the cloud API call.
type missCred struct {
	clientPublic  string
	clientPrivate string
	devicePublic  string
	sign          string
	vendor        string
	uid           string // only for TUTK
	expire        time.Time
}

var missCreds = map[string]missCred{}
var missCredsMu sync.Mutex

// dropMissCred invalidates the cached credentials for one camera (did), so the
// next dial re-fetches a fresh sign/key pair from the cloud.
func dropMissCred(cacheKey string) {
	missCredsMu.Lock()
	delete(missCreds, cacheKey)
	missCredsMu.Unlock()
}

// isMissAuthErr reports whether a dial failure is a device-side authentication
// rejection (miss login returns "miss: auth: {\"result\":\"failed\",...}").
// Such failures point to a stale/unaccepted credential rather than a network
// problem, so the cached credential should be discarded and retried.
func isMissAuthErr(err error) bool {
	return err != nil && strings.Contains(err.Error(), "miss: auth:")
}

func getCloud(userID string) (*xiaomi.Cloud, error) {
	cloudsMu.Lock()
	defer cloudsMu.Unlock()

	if cloud := clouds[userID]; cloud != nil {
		return cloud, nil
	}

	cloud := xiaomi.NewCloud(AppXiaomiHome)
	if err := cloud.LoginWithToken(userID, tokens[userID]); err != nil {
		return nil, err
	}
	if clouds == nil {
		clouds = map[string]*xiaomi.Cloud{userID: cloud}
	} else {
		clouds[userID] = cloud
	}
	return cloud, nil
}

func cloudRequest(userID, region, apiURL, params string) ([]byte, error) {
	cloud, err := getCloud(userID)
	if err != nil {
		return nil, err
	}
	return cloud.Request(GetBaseURL(region), apiURL, params, nil)
}

func cloudUserRequest(user *url.Userinfo, apiURL, params string) ([]byte, error) {
	userID := user.Username()
	region, _ := user.Password()
	return cloudRequest(userID, region, apiURL, params)
}

func getCameraURL(url *url.URL) (string, error) {
	model := url.Query().Get("model")

	// It is not known which models need to be awakened.
	// Probably all the doorbells and all the battery cameras.
	if strings.Contains(model, ".cateye.") {
		_ = wakeUpCamera(url)
	}

	// The getMissURL request has a fallback to getP2PURL.
	// But for known models we can save one request to the cloud.
	if xiaomi.IsLegacy(model) {
		return getLegacyURL(url)
	}
	return getMissURL(url)
}

func getLegacyURL(url *url.URL) (string, error) {
	query := url.Query()

	clientPublic, clientPrivate, err := crypto.GenerateKey()
	if err != nil {
		return "", err
	}

	params := fmt.Sprintf(`{"did":"%s","toSignAppData":"%x"}`, query.Get("did"), clientPublic)

	userID := url.User.Username()
	region, _ := url.User.Password()
	res, err := cloudRequest(userID, region, "/device/devicepass", params)
	if err != nil {
		return "", err
	}

	var v struct {
		UID       string `json:"p2p_id"`
		Password  string `json:"password"`
		PublicKey string `json:"p2p_dev_public_key"`
		Sign      string `json:"signForAppData"`
	}
	if err = json.Unmarshal(res, &v); err != nil {
		return "", err
	}

	query.Set("uid", v.UID)

	if v.Sign != "" {
		query.Set("client_public", hex.EncodeToString(clientPublic))
		query.Set("client_private", hex.EncodeToString(clientPrivate))
		query.Set("device_public", v.PublicKey)
		query.Set("sign", v.Sign)
	} else {
		query.Set("password", v.Password)
	}

	url.RawQuery = query.Encode()
	return url.String(), nil
}

func getMissURL(url *url.URL) (string, error) {
	query := url.Query()
	region, _ := url.User.Password()

	// Check credential cache first. The second channel of a dual-channel
	// camera can reuse the same credentials without a cloud API call.
	cacheKey := url.User.Username() + ":" + region + ":" + query.Get("did")
	missCredsMu.Lock()
	if cred, ok := missCreds[cacheKey]; ok && time.Now().Before(cred.expire) {
		missCredsMu.Unlock()
		query.Set("client_public", cred.clientPublic)
		query.Set("client_private", cred.clientPrivate)
		query.Set("device_public", cred.devicePublic)
		query.Set("sign", cred.sign)
		query.Set("vendor", cred.vendor)
		if cred.uid != "" {
			query.Set("uid", cred.uid)
		}
		url.RawQuery = query.Encode()
		return url.String(), nil
	} else if ok {
		// cached credential expired: drop it and re-fetch from the cloud below
		delete(missCreds, cacheKey)
	}
	missCredsMu.Unlock()

	clientPublic, clientPrivate, err := crypto.GenerateKey()
	if err != nil {
		return "", err
	}

	params := fmt.Sprintf(
		`{"app_pubkey":"%x","did":"%s","support_vendors":"TUTK_CS2_MTP"}`,
		clientPublic, query.Get("did"),
	)

	res, err := cloudUserRequest(url.User, "/v2/device/miss_get_vendor", params)
	if err != nil {
		if strings.Contains(err.Error(), "no available vendor support") {
			return getLegacyURL(url)
		}
		return "", err
	}

	var v struct {
		Vendor struct {
			ID     byte `json:"vendor"`
			Params struct {
				UID string `json:"p2p_id"`
			} `json:"vendor_params"`
		} `json:"vendor"`
		PublicKey string `json:"public_key"`
		Sign      string `json:"sign"`
	}
	if err = json.Unmarshal(res, &v); err != nil {
		return "", err
	}

	cpub := hex.EncodeToString(clientPublic)
	cpriv := hex.EncodeToString(clientPrivate)
	vendor := getVendorName(v.Vendor.ID)

	query.Set("client_public", cpub)
	query.Set("client_private", cpriv)
	query.Set("device_public", v.PublicKey)
	query.Set("sign", v.Sign)
	query.Set("vendor", vendor)

	var uid string
	if v.Vendor.ID == 1 {
		uid = v.Vendor.Params.UID
		query.Set("uid", uid)
	}

	// Cache the credentials for dual-channel reuse.
	missCredsMu.Lock()
	missCreds[cacheKey] = missCred{
		clientPublic:  cpub,
		clientPrivate: cpriv,
		devicePublic:  v.PublicKey,
		sign:          v.Sign,
		vendor:        vendor,
		uid:           uid,
		expire:        time.Now().Add(missCredTTL),
	}
	missCredsMu.Unlock()

	url.RawQuery = query.Encode()
	return url.String(), nil
}

func getVendorName(i byte) string {
	switch i {
	case 1:
		return "tutk"
	case 3:
		return "agora"
	case 4:
		return "cs2"
	case 6:
		return "mtp"
	}
	return fmt.Sprintf("%d", i)
}

func wakeUpCamera(url *url.URL) error {
	const params = `{"id":1,"method":"wakeup","params":{"video":"1"}}`
	did := url.Query().Get("did")
	_, err := cloudUserRequest(url.User, "/home/rpc/"+did, params)
	return err
}

func apiXiaomi(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case "GET":
		apiDeviceList(w, r)
	case "POST":
		apiAuth(w, r)
	}
}

type commandSender interface {
	SendCommand(cmd uint32, payload []byte) ([]byte, error)
}

// apiCommand sends a raw MISS command to a playing Xiaomi stream, e.g. PTZ:
// POST /api/xiaomi/command?src=camera1&cmd=0x112&data={"operation":1}
func apiCommand(w http.ResponseWriter, r *http.Request) {
	if r.Method != "POST" {
		http.Error(w, "", http.StatusMethodNotAllowed)
		return
	}

	query := r.URL.Query()
	stream := streams.Get(query.Get("src"))
	if stream == nil {
		http.Error(w, "stream not found", http.StatusNotFound)
		return
	}

	cmd, err := strconv.ParseUint(query.Get("cmd"), 0, 32)
	if err != nil {
		http.Error(w, "wrong cmd", http.StatusBadRequest)
		return
	}

	for _, conn := range stream.Conns() {
		sender, ok := conn.(commandSender)
		if !ok {
			continue
		}

		reply, err := sender.SendCommand(uint32(cmd), []byte(query.Get("data")))
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}

		api.ResponseJSON(w, map[string]string{
			"reply": string(reply),
			"hex":   hex.EncodeToString(reply),
		})
		return
	}

	// Fallback: legacy/TUTK cameras have no MISS command channel. Drive the
	// motor over the local miIO UDP channel (set_motor) using the device token
	// cached by the HA xiaomi_miot integration.
	if err := miioFallback(w, stream, query.Get("data")); err != nil {
		http.Error(w, err.Error(), http.StatusConflict)
	}
}

// miioCacheEntry caches resolved miIO device token per camera.
type miioCacheEntry struct {
	token []byte
	at    time.Time
}

var miioCache = map[string]*miioCacheEntry{}
var miioCacheMu sync.Mutex

func miioFallback(w http.ResponseWriter, stream *streams.Stream, data string) error {
	var params map[string]any
	if data != "" {
		if err := json.Unmarshal([]byte(data), &params); err != nil {
			return fmt.Errorf("miio: bad payload: %w", err)
		}
	}

	var src string
	if sources := stream.Sources(); len(sources) > 0 {
		src = sources[0]
	}
	u, err := url.Parse(src)
	if err != nil {
		return err
	}
	did := u.Query().Get("did")
	user := u.User.Username()
	region, _ := u.User.Password()
	model := u.Query().Get("model")

	// The local miIO UDP fallback exists only for legacy/TUTK cameras that
	// have no MISS command channel. Newer miss cameras should drive their
	// motor over the active stream; otherwise report the idle state fast.
	if !xiaomi.IsLegacy(model) {
		return errors.New("no active MISS connection")
	}

	// The storage cache's localip can be stale; the source URL host is the
	// address go2rtc actually dials, so it wins.
	ip := u.Hostname()
	token, err := lookupMiIO(user, region, did)
	if err != nil {
		return err
	}

	res, err := miio.New(ip, token).Call("set_motor", params)
	if err != nil {
		return err
	}
	api.ResponseJSON(w, map[string]any{"result": res})
	return nil
}

// lookupMiIO resolves a camera's miIO token from the HA xiaomi_miot storage
// cache, with a short in-memory cache.
func lookupMiIO(user, region, did string) ([]byte, error) {
	if did == "" {
		return nil, errors.New("miio: missing did")
	}
	key := user + ":" + region + ":" + did

	miioCacheMu.Lock()
	if e := miioCache[key]; e != nil && time.Since(e.at) < 5*time.Minute {
		miioCacheMu.Unlock()
		return e.token, nil
	}
	miioCacheMu.Unlock()

	f := filepath.Join(filepath.Dir(app.ConfigPath), ".storage", "xiaomi_miot",
		fmt.Sprintf("devices-%s-%s.json", user, region))
	raw, err := os.ReadFile(f)
	if err != nil {
		return nil, fmt.Errorf("miio: read device cache: %w", err)
	}

	var v struct {
		Data struct {
			Devices []struct {
				Did   string `json:"did"`
				Model string `json:"model"`
				Token string `json:"token"`
			} `json:"devices"`
		} `json:"data"`
	}
	if err = json.Unmarshal(raw, &v); err != nil {
		return nil, fmt.Errorf("miio: parse device cache: %w", err)
	}

	for _, d := range v.Data.Devices {
		if d.Did != did {
			continue
		}
		token, err := hex.DecodeString(d.Token)
		if err != nil || len(token) != 16 {
			return nil, errors.New("miio: bad device token")
		}
		miioCacheMu.Lock()
		miioCache[key] = &miioCacheEntry{token: token, at: time.Now()}
		miioCacheMu.Unlock()
		return token, nil
	}
	return nil, fmt.Errorf("miio: device %s not found", did)
}

func apiDeviceList(w http.ResponseWriter, r *http.Request) {
	query := r.URL.Query()

	user := query.Get("id")
	if user == "" {
		cloudsMu.Lock()
		users := make([]string, 0, len(tokens))
		for s := range tokens {
			users = append(users, s)
		}
		cloudsMu.Unlock()

		api.ResponseJSON(w, users)
		return
	}

	err := func() error {
		region := query.Get("region")
		res, err := cloudRequest(user, region, "/v2/home/device_list_page", "{}")
		if err != nil {
			return err
		}
		var v struct {
			List []*Device `json:"list"`
		}

		log.Trace().Str("user", user).Msgf("[xiaomi] devices list: %s", res)

		if err = json.Unmarshal(res, &v); err != nil {
			return err
		}

		var items []*api.Source

		for _, device := range v.List {
			if !device.HasCamera() {
				continue
			}
			items = append(items, &api.Source{
				Name: device.Name,
				Info: fmt.Sprintf("ip: %s, mac: %s", device.IP, device.MAC),
				URL:  fmt.Sprintf("xiaomi://%s:%s@%s?did=%s&model=%s", user, region, device.IP, device.Did, device.Model),
			})
		}

		api.ResponseSources(w, items)
		return nil
	}()

	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
	}
}

type Device struct {
	Did   string `json:"did"`
	Name  string `json:"name"`
	Model string `json:"model"`
	MAC   string `json:"mac"`
	IP    string `json:"localip"`
}

func (d *Device) HasCamera() bool {
	return strings.Contains(d.Model, ".camera.") ||
		strings.Contains(d.Model, ".cateye.") ||
		strings.Contains(d.Model, ".feeder.")
}

var auth *xiaomi.Cloud

func apiAuth(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	username := r.Form.Get("username")
	password := r.Form.Get("password")
	captcha := r.Form.Get("captcha")
	verify := r.Form.Get("verify")
	qr := r.Form.Get("qr")

	var err error
	var qrPending bool
	var qrInfo *xiaomi.QRLogin

	switch {
	case qr == "start":
		auth = xiaomi.NewCloud(AppXiaomiHome)
		qrInfo, err = auth.QRStart()
	case qr == "poll":
		if auth == nil {
			http.Error(w, "qr login not started", http.StatusBadRequest)
			return
		}
		qrPending, err = auth.QRPoll()
	case username != "" || password != "":
		auth = xiaomi.NewCloud(AppXiaomiHome)
		err = auth.Login(username, password)
	case captcha != "":
		err = auth.LoginWithCaptcha(captcha)
	case verify != "":
		err = auth.LoginWithVerify(verify)
	default:
		http.Error(w, "wrong request", http.StatusBadRequest)
		return
	}

	if err != nil {
		var login *xiaomi.LoginError
		if errors.As(err, &login) {
			w.Header().Set("Content-Type", api.MimeJSON)
			w.WriteHeader(http.StatusUnauthorized)
			_ = json.NewEncoder(w).Encode(err)
			return
		}

		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", api.MimeJSON)

	if qrInfo != nil {
		_ = json.NewEncoder(w).Encode(qrInfo)
		return
	}

	if qrPending {
		_ = json.NewEncoder(w).Encode(map[string]bool{"pending": true})
		return
	}

	// successful login (password flow or finished qr poll)
	userID, token := auth.UserToken()
	auth = nil

	cloudsMu.Lock()
	if tokens == nil {
		tokens = map[string]string{userID: token}
	} else {
		tokens[userID] = token
	}
	cloudsMu.Unlock()

	// Store the token encrypted; the plaintext never touches the config file.
	stored, err := encryptToken(token)
	if err != nil {
		log.Warn().Err(err).Msg("[xiaomi] token encryption failed, storing plaintext")
		stored = token
	}

	if err = app.PatchConfig([]string{"xiaomi", userID}, stored); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	// 登录成功后立刻把账号下所有摄像头接进配置，用户无需再逐个「添加」。
	TriggerAutoSync("登录")
}

// apiSync 手动触发一次账号同步（POST），也用于查询同步状态（GET）。
func apiSync(w http.ResponseWriter, r *http.Request) {
	if r.Method != "POST" {
		autoMu.Lock()
		running := autoRunning
		enabled := autoCfg.enabled
		names := make([]string, 0, len(autoStreams))
		for name := range autoStreams {
			names = append(names, name)
		}
		autoMu.Unlock()
		sort.Strings(names)
		api.ResponseJSON(w, map[string]any{"enabled": enabled, "running": running, "auto": names})
		return
	}

	TriggerAutoSync("手动")
	api.ResponseJSON(w, map[string]bool{"ok": true})
}

const AppXiaomiHome = "xiaomiio"

func GetBaseURL(region string) string {
	switch region {
	case "de", "i2", "ru", "sg", "us":
		return "https://" + region + ".api.io.mi.com/app"
	}
	return "https://api.io.mi.com/app"
}

// apiStream 面板的流增删改。go2rtc 自带的 /api/streams 会用 yaml.Patch 重写
// 配置，容易把相邻条目缩进弄坏，这里统一走行级编辑器。
// POST /api/xiaomi/stream?action=set&name=&src=
// POST /api/xiaomi/stream?action=delete&name=
// POST /api/xiaomi/stream?action=rename&old=&name=
func apiStream(w http.ResponseWriter, r *http.Request) {
	if r.Method != "POST" {
		http.Error(w, "", http.StatusMethodNotAllowed)
		return
	}
	q := r.URL.Query()
	action, name := q.Get("action"), q.Get("name")
	if name == "" {
		http.Error(w, "name required", http.StatusBadRequest)
		return
	}

	var (
		updates map[string][]string
		deletes []string
	)
	switch action {
	case "set":
		src := q.Get("src")
		if src == "" {
			http.Error(w, "src required", http.StatusBadRequest)
			return
		}
		updates = map[string][]string{name: {src}}
	case "delete":
		deletes = []string{name}
	case "rename":
		old := q.Get("old")
		if old == "" {
			http.Error(w, "old required", http.StatusBadRequest)
			return
		}
		list := streams.GetAllSources()[old]
		if len(list) == 0 {
			http.Error(w, "stream not found", http.StatusNotFound)
			return
		}
		updates = map[string][]string{name: list}
		deletes = []string{old}
	default:
		http.Error(w, "bad action", http.StatusBadRequest)
		return
	}

	if err := app.EditConfig(func(text string) (string, error) {
		return cfgSetStreams(text, updates, deletes)
	}); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	switch action {
	case "set":
		if _, err := streams.New(name, q.Get("src")); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
	case "delete":
		streams.Delete(name)
		autoMu.Lock()
		delete(autoStreams, name)
		autoMu.Unlock()
	case "rename":
		old := q.Get("old")
		if _, err := streams.New(name, updates[name]...); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		streams.Delete(old)
		autoMu.Lock()
		if autoStreams[old] {
			delete(autoStreams, old)
			autoStreams[name] = true
		}
		autoMu.Unlock()
	}

	api.ResponseJSON(w, map[string]bool{"ok": true})
}
