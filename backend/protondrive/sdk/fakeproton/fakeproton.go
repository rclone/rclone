// Package fakeproton is an in-memory Proton server for tests.
//
// It implements the parts of the API used by the Proton Drive SDK, with the
// checks the real server does as far as they are known. As everything is
// encrypted by the client it only stores what it is given.
package fakeproton

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/ProtonMail/go-srp"
	"github.com/ProtonMail/gopenpgp/v3/crypto"
)

// The only user
const (
	Username        = "user@proton.example"
	Password        = "correct horse"
	MailboxPassword = "battery staple"
	TwoFactorCode   = "123456"
	StorageHost     = "storage.proton.example"

	maxSpace  = 1 << 40
	bits      = 2048
	pageSize  = 150
	blockSize = 4 << 20

	codeOutOfSync     = 2000
	codeAlreadyExists = 2500
	codeNotExists     = 2501
)

// Published by Proton, which has to sign it
const modulus = `-----BEGIN PGP SIGNED MESSAGE-----
Hash: SHA256

W2z5HBi8RvsfYzZTS7qBaUxxPhsfHJFZpu3Kd6s1JafNrCCH9rfvPLrfuqocxWPgWDH2R8neK7PkNvjxto9TStuY5z7jAzWRvFWN9cQhAKkdWgy0JY6ywVn22+HFpF4cYesHrqFIKUPDMSSIlWjBVmEJZ/MusD44ZT29xcPrOqeZvwtCffKtGAIjLYPZIEbZKnDM1Dm3q2K/xS5h+xdhjnndhsrkwm9U9oyA2wxzSXFL+pdfj2fOdRwuR5nW0J2NFrq3kJjkRmpO/Genq1UW+TEknIWAb6VzJJJA244K/H8cnSx2+nSNZO3bbo6Ys228ruV9A8m6DhxmS+bihN3ttQ==
-----BEGIN PGP SIGNATURE-----
Version: ProtonMail
Comment: https://protonmail.com

wl4EARYIABAFAlwB1j0JEDUFhcTpUY8mAAD8CgEAnsFnF4cF0uSHKkXa1GIa
GO86yMV4zDZEZcDSJo0fgr8A/AlupGN9EdHlsrZLmTA1vhIx+rOgxdEff28N
kvNM7qIK
=q6vu
-----END PGP SIGNATURE-----`

type object = map[string]any

// Server is an http.RoundTripper which answers the requests itself.
type Server struct {
	// Intercept can answer a request instead of the server, or return nil.
	Intercept func(req *http.Request) *http.Response
	// These make the account need more to log in
	TwoFactor        bool
	TwoPasswordMode  bool
	verifier         []byte
	salt             []byte
	keySalt          []byte
	userKey          object
	addressKey       object
	addressPublicKey string

	mu       sync.Mutex
	srp      *srp.Server
	sessions map[string]*session // by UID
	logins   int
	requests map[string]int // by method and path

	volume object // the share, or nil
	root   string
	links  map[string]*link
	blocks map[string]*block // by token
	events []object
	usage  int64
}

type session struct {
	access, refresh string
	authenticated   bool // passed 2FA
}

type link struct {
	id, parent string
	data       object // as sent to clients
	hash       string
	folder     object
	file       object
	trashed    int64
	created    int64
	active     *revision
	drafts     map[string]*revision
}

type revision struct {
	id        string
	clientUID any
	code      []byte
	created   int64
	fields    object
	blocks    map[int]*block
}

type block struct {
	index int
	token string
	data  []byte
	// what the client claims about data
	verification []byte
	code         []byte
}

func randomID() string {
	b := make([]byte, 32)
	_, _ = rand.Read(b)
	return base64.URLEncoding.EncodeToString(b)
}

func must[T any](v T, err error) T {
	if err != nil {
		panic(err)
	}
	return v
}

// New makes a server for an account that never used the drive.
func New() *Server {
	return newServer(Password)
}

// NewTwoPassword makes a server for an account with a mailbox password.
func NewTwoPassword() *Server {
	s := newServer(MailboxPassword)
	s.TwoPasswordMode = true
	return s
}

func newServer(keyPassword string) *Server {
	s := &Server{
		sessions: map[string]*session{},
		requests: map[string]int{},
		links:    map[string]*link{},
		blocks:   map[string]*block{},
		salt:     must(srp.RandomBytes(10)),
		keySalt:  must(srp.RandomBytes(16)),
	}
	auth := must(srp.NewAuthForVerifier([]byte(Password), modulus, s.salt))
	s.verifier = must(auth.GenerateVerifier(bits))

	pgp := crypto.PGP()
	hashed := must(srp.MailboxPassword([]byte(keyPassword), s.keySalt))
	passphrase := hashed[len(hashed)-31:]
	userKey := must(pgp.KeyGeneration().AddUserId("user", Username).New().GenerateKey())
	addressKey := must(pgp.KeyGeneration().AddUserId(Username, Username).New().GenerateKey())
	s.userKey = object{"ID": "userkey", "Primary": 1, "Active": 1, "PrivateKey": must(must(pgp.LockKey(userKey, passphrase)).Armor())}

	token := []byte(hex.EncodeToString(must(srp.RandomBytes(32))))
	encrypted := must(must(pgp.Encryption().Recipient(userKey).New()).Encrypt(token))
	signature := must(must(pgp.Sign().SigningKey(userKey).Detached().New()).Sign(token, crypto.Armor))
	s.addressKey = object{
		"ID": "addresskey", "Primary": 1, "Active": 1,
		"PrivateKey": must(must(pgp.LockKey(addressKey, token)).Armor()),
		"Token":      must(encrypted.Armor()),
		"Signature":  string(signature),
	}
	s.addressPublicKey = must(addressKey.GetArmoredPublicKey())
	s.addEvent(-1, nil)
	return s
}

// ExpireTokens makes the server reject the access tokens it gave out, and
// the refresh tokens too if all is set.
func (s *Server) ExpireTokens(all bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, session := range s.sessions {
		session.access = randomID()
		if all {
			session.refresh = randomID()
		}
	}
}

// Logins returns the number of successful logins.
func (s *Server) Logins() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.logins
}

// Sessions returns the number of open sessions.
func (s *Server) Sessions() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.sessions)
}

// Requests returns the number of requests with the method and path, which has
// * in the place of IDs, since the last call to ResetRequests.
func (s *Server) Requests(methodAndPath string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.requests[methodAndPath]
}

// ResetRequests sets the counts returned by Requests to 0.
func (s *Server) ResetRequests() {
	s.mu.Lock()
	defer s.mu.Unlock()
	clear(s.requests)
}

// Drafts returns the number of uploads which are not committed.
func (s *Server) Drafts() (n int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, l := range s.links {
		n += len(l.drafts)
	}
	return n
}

// CorruptBlocks changes the stored content of all files.
func (s *Server) CorruptBlocks() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, b := range s.blocks {
		if len(b.data) > 0 {
			b.data[len(b.data)/2] ^= 1
		}
	}
}

type apiError struct {
	status  int
	code    int
	message string
	details any
}

func fail(status, code int, message string) {
	panic(&apiError{status: status, code: code, message: message})
}

var idPattern = regexp.MustCompile(`/[A-Za-z0-9_=-]{44}`)

// RoundTrip implements http.RoundTripper
func (s *Server) RoundTrip(req *http.Request) (*http.Response, error) {
	if err := req.Context().Err(); err != nil {
		return nil, err
	}
	if s.Intercept != nil {
		if res := s.Intercept(req); res != nil {
			return res, nil
		}
	}
	var body []byte
	if req.Body != nil {
		var err error
		if body, err = io.ReadAll(req.Body); err != nil {
			return nil, err
		}
		_ = req.Body.Close()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.requests[req.Method+" "+idPattern.ReplaceAllString(req.URL.Path, "/*")]++
	res := httptest.NewRecorder()
	res.Header().Set("Date", time.Now().UTC().Format(http.TimeFormat))
	func() {
		defer func() {
			switch err := recover().(type) {
			case nil:
			case *apiError:
				res.Header().Set("Content-Type", "application/json")
				res.WriteHeader(err.status)
				_ = json.NewEncoder(res).Encode(object{"Code": err.code, "Error": err.message, "Details": err.details})
			default:
				panic(err)
			}
		}()
		if req.URL.Host == StorageHost {
			s.serveStorage(res, req, body)
			return
		}
		result := s.serveAPI(req, body)
		if result == nil {
			result = object{}
		}
		if result["Code"] == nil {
			result["Code"] = 1000
		}
		res.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(res).Encode(result)
	}()
	result := res.Result()
	result.Request = req
	return result, nil
}

func formFile(req *http.Request, body []byte, name string) []byte {
	req = &http.Request{Method: req.Method, Header: req.Header, Body: io.NopCloser(bytes.NewReader(body))}
	if err := req.ParseMultipartForm(64 << 20); err != nil {
		fail(400, 1, err.Error())
	}
	f, _, err := req.FormFile(name)
	if err != nil {
		return nil
	}
	return must(io.ReadAll(f))
}

func (s *Server) serveStorage(res http.ResponseWriter, req *http.Request, body []byte) {
	if req.Header.Get("Authorization") != "" || req.Header.Get("x-pm-uid") != "" {
		panic("sent credentials to the storage server")
	}
	b := s.blocks[req.Header.Get("pm-storage-token")]
	if b == nil {
		fail(404, codeNotExists, "Unknown block")
	}
	if req.Method == "GET" {
		_, _ = res.Write(b.data)
		return
	}
	b.data = formFile(req, body, "Block")
	b.verify()
	_, _ = res.Write([]byte(`{"Code":1000}`))
}

// verify checks that the client could decrypt the block
func (b *block) verify() {
	for i := range b.code {
		var c byte
		if i < len(b.data) {
			c = b.data[i]
		}
		if b.verification[i] != b.code[i]^c {
			fail(422, 200501, "Block verification failed")
		}
	}
}

func (s *Server) serveAPI(req *http.Request, body []byte) object {
	// The real server accepts a double slash too, which the SDK sometimes sends
	path := strings.Replace(req.URL.Path, "//", "/", 1)
	if !strings.HasPrefix(req.Header.Get("x-pm-appversion"), "external-drive-") {
		fail(400, 5003, "Bad app version")
	}
	var in map[string]any
	if strings.HasPrefix(req.Header.Get("Content-Type"), "multipart/") {
		_ = json.Unmarshal(formFile(req, body, "Metadata"), &in)
	} else if len(body) > 0 {
		if err := json.Unmarshal(body, &in); err != nil {
			fail(400, 1, err.Error())
		}
	}
	str := func(key string) string {
		v, _ := in[key].(string)
		return v
	}

	switch req.Method + " " + path {
	case "POST /core/v4/auth/info":
		s.srp = must(srp.NewServerFromSigned(modulus, s.verifier, bits))
		return object{
			"Version":         4,
			"Modulus":         modulus,
			"ServerEphemeral": base64.StdEncoding.EncodeToString(must(s.srp.GenerateChallenge())),
			"Salt":            base64.StdEncoding.EncodeToString(s.salt),
			"SRPSession":      "srp",
		}
	case "POST /core/v4/auth":
		ephemeral, _ := base64.StdEncoding.DecodeString(str("ClientEphemeral"))
		proof, _ := base64.StdEncoding.DecodeString(str("ClientProof"))
		serverProof, err := s.srp.VerifyProofs(ephemeral, proof)
		if err != nil || str("Username") != Username {
			fail(422, 8002, "Incorrect login credentials. Please try again")
		}
		s.logins++
		uid := randomID()
		session := &session{access: randomID(), refresh: randomID(), authenticated: !s.TwoFactor}
		s.sessions[uid] = session
		result := object{
			"UID": uid, "AccessToken": session.access, "RefreshToken": session.refresh,
			"ServerProof":  base64.StdEncoding.EncodeToString(serverProof),
			"PasswordMode": 1, "2FA": object{"Enabled": 0},
		}
		if s.TwoPasswordMode {
			result["PasswordMode"] = 2
		}
		if s.TwoFactor {
			result["2FA"] = object{"Enabled": 1}
		}
		return result
	}

	uid := req.Header.Get("x-pm-uid")
	session := s.sessions[uid]
	if path == "/auth/v4/refresh" {
		if session == nil || str("RefreshToken") != session.refresh {
			fail(422, 10013, "Invalid refresh token")
		}
		session.access, session.refresh = randomID(), randomID()
		return object{"UID": uid, "AccessToken": session.access, "RefreshToken": session.refresh}
	}
	if session == nil || req.Header.Get("Authorization") != "Bearer "+session.access {
		fail(401, 401, "Invalid access token")
	}
	if path == "/core/v4/auth/2fa" {
		if str("TwoFactorCode") != TwoFactorCode {
			delete(s.sessions, uid)
			fail(422, 8002, "Incorrect code")
		}
		session.authenticated = true
		return nil
	}
	if !session.authenticated {
		fail(403, 9101, "2FA needed")
	}
	switch req.Method + " " + path {
	case "DELETE /auth/v4":
		delete(s.sessions, uid)
		return nil
	case "GET /core/v4/users":
		return object{"User": object{"ID": "user", "MaxSpace": int64(maxSpace), "UsedSpace": s.usage, "Keys": []object{s.userKey}}}
	case "GET /core/v4/keys/salts":
		return object{"KeySalts": []object{{"ID": "userkey", "KeySalt": base64.StdEncoding.EncodeToString(s.keySalt)}}}
	case "GET /core/v4/addresses":
		return object{"Addresses": []object{{"ID": "address", "Email": Username, "Keys": []object{s.addressKey}}}}
	case "GET /core/v4/keys/all":
		if req.URL.Query().Get("Email") != Username {
			fail(422, 33102, "This address does not exist")
		}
		return object{"Address": object{"Keys": []object{{"PublicKey": s.addressPublicKey}}}}
	}
	return s.serveDrive(req, strings.Split(strings.TrimPrefix(strings.TrimPrefix(path, "/drive/"), "v2/"), "/"), in, formOf(req, body))
}

func formOf(req *http.Request, body []byte) func(string) []byte {
	return func(name string) []byte { return formFile(req, body, name) }
}

func (s *Server) serveDrive(req *http.Request, path []string, in object, form func(string) []byte) object {
	route := req.Method + " " + path[0]
	if path[0] == "volumes" && len(path) > 2 {
		if s.volume == nil || path[1] != s.volume["VolumeID"] {
			fail(422, codeNotExists, "Unknown volume")
		}
		path = path[2:]
		route = req.Method
		for i, part := range path {
			if i%2 == 1 && (i < len(path)-1 || part != "small" && part != "latest" && part != "delete_multiple") {
				part = "*"
			}
			route += " " + part
		}
	}
	id := func(i int) string { return path[i] }

	switch route {
	case "GET shares":
		if s.volume == nil {
			fail(422, codeNotExists, "No volume")
		}
		if path[1] != "my-files" {
			return s.volume
		}
		return object{
			"Volume": object{"VolumeID": s.volume["VolumeID"]},
			"Share": object{
				"ShareID": s.volume["ShareID"], "CreatorEmail": Username, "AddressID": "address",
				"Key": s.volume["Key"], "Passphrase": s.volume["Passphrase"], "PassphraseSignature": s.volume["PassphraseSignature"],
			},
			"Link": s.view(s.links[s.root]),
		}
	case "GET volumes":
		return object{"Volume": object{"Share": object{"ShareID": s.volume["ShareID"]}}}
	case "POST volumes":
		s.root = randomID()
		s.volume = object{
			"VolumeID": randomID(), "ShareID": randomID(), "LinkID": s.root, "Creator": Username, "AddressID": "address", "Type": 1,
			"Key": in["ShareKey"], "Passphrase": in["SharePassphrase"], "PassphraseSignature": in["SharePassphraseSignature"],
		}
		s.links[s.root] = &link{
			id: s.root, created: time.Now().Unix(),
			data: object{
				"Name": in["FolderName"], "NodeKey": in["FolderKey"], "NodePassphrase": in["FolderPassphrase"],
				"NodePassphraseSignature": in["FolderPassphraseSignature"], "SignatureEmail": Username, "NameSignatureEmail": Username,
			},
			folder: object{"NodeHashKey": in["FolderHashKey"]},
		}
		return object{"Volume": object{"ID": s.volume["VolumeID"], "Share": object{"ShareID": s.volume["ShareID"], "LinkID": s.root}}}

	case "POST links":
		links := []object{}
		for _, id := range in["LinkIDs"].([]any) {
			if l := s.links[id.(string)]; l != nil {
				links = append(links, s.view(l))
			}
		}
		return object{"Links": links}
	case "GET folders * children":
		s.folder(id(1))
		var ids []string
		for _, l := range s.links {
			if l.parent == id(1) && l.trashed == 0 && (l.folder != nil || l.active != nil) {
				ids = append(ids, l.id)
			}
		}
		slices.Sort(ids)
		if anchor := req.URL.Query().Get("AnchorID"); anchor != "" {
			i, _ := slices.BinarySearch(ids, anchor)
			ids = ids[i+1:]
		}
		more := len(ids) > pageSize
		anchor := any(nil)
		if more {
			ids = ids[:pageSize]
			anchor = ids[pageSize-1]
		}
		return object{"LinkIDs": append([]string{}, ids...), "More": more, "AnchorID": anchor}
	case "POST links * checkAvailableHashes":
		available := []any{}
		for _, hash := range in["Hashes"].([]any) {
			if !s.nameTaken(id(1), hash.(string)) {
				available = append(available, hash)
			}
		}
		return object{"AvailableHashes": available, "PendingHashes": []any{}}
	case "POST folders":
		l := s.newLink(in, "Hash")
		l.folder = object{"NodeHashKey": in["NodeHashKey"], "XAttr": in["XAttr"]}
		s.addEvent(1, l)
		return object{"Folder": object{"ID": l.id}}
	case "PUT links * rename":
		l := s.link(id(1))
		if in["OriginalHash"] != l.hash {
			fail(422, codeOutOfSync, "Out of sync")
		}
		s.checkName(l.parent, in["Hash"].(string), l.id)
		l.data["Name"], l.data["NameSignatureEmail"], l.hash = in["Name"], in["NameSignatureEmail"], in["Hash"].(string)
		s.addEvent(3, l)
		return nil
	case "PUT links * move":
		l := s.link(id(1))
		if in["OriginalHash"] != l.hash {
			fail(422, codeOutOfSync, "Out of sync")
		}
		parent := in["ParentLinkID"].(string)
		s.folder(parent)
		s.checkName(parent, in["Hash"].(string), l.id)
		l.parent, l.hash = parent, in["Hash"].(string)
		update(l.data, in, "Name", "NameSignatureEmail", "NodePassphrase", "NodePassphraseSignature", "SignatureEmail")
		s.addEvent(3, l)
		return nil
	case "POST links * copy":
		src := s.link(id(1))
		if src.active == nil {
			fail(422, 2001, "Can only copy files")
		}
		parent := in["TargetParentLinkID"].(string)
		s.folder(parent)
		s.checkName(parent, in["Hash"].(string), "")
		l := &link{id: randomID(), parent: parent, hash: in["Hash"].(string), created: time.Now().Unix(), data: object{}, file: src.file, drafts: map[string]*revision{}}
		update(l.data, src.data, "Name", "NodeKey", "NameSignatureEmail", "NodePassphrase", "NodePassphraseSignature", "SignatureEmail")
		update(l.data, in, "Name", "NameSignatureEmail", "NodePassphrase", "NodePassphraseSignature", "SignatureEmail")
		active := *src.active
		active.id = randomID()
		l.active = &active
		s.links[l.id] = l
		s.addEvent(1, l)
		return object{"LinkID": l.id}
	case "POST trash_multiple":
		return s.each(in, func(id string) {
			l := s.link(id)
			l.trashed = time.Now().Unix()
			s.addEvent(3, l)
		})
	case "GET trash":
		return object{"Trash": []object{}}
	case "DELETE trash":
		for _, l := range s.links {
			if l.trashed != 0 {
				s.delete(l)
			}
		}
		return nil
	case "POST delete_multiple":
		return s.each(in, func(id string) {
			l := s.links[id]
			if l == nil || l.active != nil || l.folder != nil {
				fail(422, codeNotExists, "Not a draft")
			}
			delete(s.links, id)
		})

	case "POST files", "POST files small":
		hash := "Hash"
		if len(path) > 1 {
			hash = "NameHash"
		}
		l := s.newLink(in, hash)
		if email := in["SignatureAddress"]; email != nil {
			l.data["SignatureEmail"], l.data["NameSignatureEmail"] = email, email
		}
		l.file = object{"MediaType": in["MIMEType"], "ContentKeyPacket": in["ContentKeyPacket"], "ContentKeyPacketSignature": in["ContentKeyPacketSignature"]}
		r := l.newRevision(in["ClientUID"])
		if len(path) > 1 {
			defer func() {
				if l.active == nil {
					delete(s.links, l.id)
				}
			}()
			s.smallUpload(l, r, in, form)
			s.addEvent(1, l)
			return object{"LinkID": l.id, "RevisionID": r.id}
		}
		return object{"File": object{"ID": l.id, "RevisionID": r.id}}
	case "POST files * revisions", "POST files * revisions small":
		l := s.link(id(1))
		if l.active == nil || in["CurrentRevisionID"] != l.active.id {
			fail(422, codeOutOfSync, "Out of sync")
		}
		for _, draft := range l.drafts {
			if draft.clientUID != in["ClientUID"] {
				panic(&apiError{422, codeAlreadyExists, "Draft already exists", object{"ConflictLinkID": l.id, "ConflictDraftRevisionID": draft.id}})
			}
		}
		clear(l.drafts)
		r := l.newRevision(in["ClientUID"])
		if len(path) > 3 {
			s.smallUpload(l, r, in, form)
			s.addEvent(2, l)
			return object{"LinkID": l.id, "RevisionID": r.id}
		}
		return object{"Revision": object{"ID": r.id}}
	case "GET links * revisions * verification":
		l := s.link(id(1))
		return object{"VerificationCode": base64.StdEncoding.EncodeToString(l.draft(id(3)).code), "ContentKeyPacket": l.file["ContentKeyPacket"]}
	case "POST blocks":
		l := s.link(in["LinkID"].(string))
		r := l.draft(in["RevisionID"].(string))
		uploads := []object{}
		for _, item := range in["BlockList"].([]any) {
			item := item.(object)
			b := r.addBlock(int(item["Index"].(float64)), item["Verifier"].(object)["Token"])
			s.blocks[b.token] = b
			uploads = append(uploads, object{"Index": b.index, "BareURL": "https://" + StorageHost + "/upload", "Token": b.token})
		}
		return object{"UploadLinks": uploads, "ThumbnailLinks": []object{}}
	case "PUT files * revisions *":
		l := s.link(id(1))
		event := 1
		if l.active != nil {
			event = 2
		}
		s.commit(l, l.draft(id(3)), in)
		s.addEvent(event, l)
		return nil
	case "DELETE files * revisions *":
		l := s.link(id(1))
		l.draft(id(3))
		delete(l.drafts, id(3))
		return nil
	case "GET files * revisions *":
		l := s.link(id(1))
		if l.active == nil || l.active.id != id(3) {
			fail(422, codeNotExists, "Unknown revision")
		}
		from, _ := strconv.Atoi(req.URL.Query().Get("FromBlockIndex"))
		size, _ := strconv.Atoi(req.URL.Query().Get("PageSize"))
		view := l.active.view()
		blocks := []object{}
		for i := max(from, 1); i <= len(l.active.blocks) && len(blocks) < size; i++ {
			b := l.active.blocks[i]
			sum := sha256.Sum256(b.data)
			blocks = append(blocks, object{
				"Index": i, "BareURL": "https://" + StorageHost + "/download", "Token": b.token,
				"Hash": base64.StdEncoding.EncodeToString(sum[:]), "SignatureEmail": Username,
			})
		}
		view["Blocks"] = blocks
		return object{"Revision": view}

	case "GET events latest":
		return object{"EventID": strconv.Itoa(len(s.events) - 1)}
	case "GET events *":
		from, err := strconv.Atoi(id(1))
		if err != nil {
			fail(422, codeNotExists, "Unknown event")
		}
		events := s.events[from+1:]
		more := len(events) > pageSize
		if more {
			events = events[:pageSize]
		}
		return object{"EventID": strconv.Itoa(from + len(events)), "More": more, "Refresh": false, "Events": append([]object{}, events...)}
	}
	panic(fmt.Sprintf("fakeproton: unknown request %s %s (%s)", req.Method, req.URL, route))
}

func update(dst, src object, keys ...string) {
	for _, key := range keys {
		if v := src[key]; v != nil {
			dst[key] = v
		}
	}
}

func (s *Server) each(in object, do func(id string)) object {
	responses := []object{}
	for _, id := range in["LinkIDs"].([]any) {
		func() {
			response := object{"Code": 1000}
			defer func() {
				if err, ok := recover().(*apiError); ok {
					response = object{"Code": err.code, "Error": err.message}
				}
				responses = append(responses, object{"LinkID": id, "Response": response})
			}()
			do(id.(string))
		}()
	}
	return object{"Code": 1001, "Responses": responses}
}

func (s *Server) link(id string) *link {
	l := s.links[id]
	if l == nil {
		fail(422, codeNotExists, "File or folder not found")
	}
	return l
}

func (s *Server) folder(id string) {
	if l := s.link(id); l.folder == nil || l.trashed != 0 {
		fail(422, codeNotExists, "Folder not found")
	}
}

// checkName fails if another link than id has the name
func (s *Server) nameTaken(parent, hash string) bool {
	for _, l := range s.links {
		if l.parent == parent && l.hash == hash && l.trashed == 0 {
			return true
		}
	}
	return false
}

func (s *Server) checkName(parent, hash, id string) {
	for _, l := range s.links {
		if l.parent != parent || l.hash != hash || l.trashed != 0 || l.id == id {
			continue
		}
		details := object{"ConflictLinkID": l.id}
		if l.active == nil {
			for _, draft := range l.drafts {
				details["ConflictDraftRevisionID"] = draft.id
				details["ConflictDraftClientUID"] = draft.clientUID
			}
		}
		panic(&apiError{422, codeAlreadyExists, "A file or folder with that name already exists", details})
	}
}

func (s *Server) newLink(in object, hashField string) *link {
	parent, hash := in["ParentLinkID"].(string), in[hashField].(string)
	s.folder(parent)
	s.checkName(parent, hash, "")
	l := &link{id: randomID(), parent: parent, hash: hash, created: time.Now().Unix(), data: object{}, drafts: map[string]*revision{}}
	update(l.data, in, "Name", "NodeKey", "NodePassphrase", "NodePassphraseSignature", "SignatureEmail")
	l.data["NameSignatureEmail"] = in["SignatureEmail"]
	s.links[l.id] = l
	return l
}

func (l *link) newRevision(clientUID any) *revision {
	r := &revision{id: randomID(), clientUID: clientUID, code: make([]byte, 32), created: time.Now().Unix(), blocks: map[int]*block{}}
	_, _ = rand.Read(r.code)
	l.drafts[r.id] = r
	return r
}

func (l *link) draft(id string) *revision {
	r := l.drafts[id]
	if r == nil {
		fail(422, codeNotExists, "Draft not found")
	}
	return r
}

func (r *revision) addBlock(index int, verification any) *block {
	token, _ := verification.(string)
	b := &block{index: index, token: randomID(), code: r.code}
	b.verification, _ = base64.StdEncoding.DecodeString(token)
	if len(b.verification) != len(b.code) {
		fail(422, 2001, "Bad verification token")
	}
	r.blocks[index] = b
	return b
}

func (s *Server) smallUpload(l *link, r *revision, in object, form func(string) []byte) {
	packet, _ := base64.StdEncoding.DecodeString(l.file["ContentKeyPacket"].(string))
	r.code = packet[len(packet)-32:]
	if data := form("ContentBlock"); data != nil {
		b := r.addBlock(1, in["ContentBlockVerificationToken"])
		b.data = data
		b.verify()
		s.blocks[b.token] = b
	}
	s.commit(l, r, in)
}

func (s *Server) commit(l *link, r *revision, in object) {
	for i := 1; i <= len(r.blocks); i++ {
		if b := r.blocks[i]; b == nil || b.data == nil || i < len(r.blocks) && len(b.data) < blockSize {
			fail(422, 200501, "Missing or incomplete block")
		}
		s.usage += int64(len(r.blocks[i].data))
	}
	if in["ManifestSignature"] == nil || in["XAttr"] == nil {
		fail(422, 2001, "Missing signature or attributes")
	}
	email := in["SignatureEmail"]
	if email == nil {
		email = in["SignatureAddress"]
	}
	r.fields = object{"ManifestSignature": in["ManifestSignature"], "XAttr": in["XAttr"], "SignatureEmail": email}
	delete(l.drafts, r.id)
	l.active = r
}

func (r *revision) view() object {
	size := 0
	for _, b := range r.blocks {
		size += len(b.data)
	}
	view := object{"ID": r.id, "RevisionID": r.id, "State": 1, "Size": size, "EncryptedSize": size, "CreateTime": r.created, "Thumbnails": []object{}}
	update(view, r.fields, "ManifestSignature", "XAttr", "SignatureEmail")
	return view
}

func (s *Server) view(l *link) object {
	data := object{
		"LinkID": l.id, "Type": 1, "State": 1, "NameHash": l.hash,
		"CreateTime": l.created, "ModifyTime": l.created, "TrashTime": nil, "ParentLinkID": nil,
		"OwnedBy": object{"Email": Username},
	}
	for k, v := range l.data {
		data[k] = v
	}
	if l.parent != "" {
		data["ParentLinkID"] = l.parent
	}
	if l.trashed != 0 {
		data["TrashTime"], data["State"] = l.trashed, 2
	}
	view := object{"Link": data, "Membership": nil, "Sharing": nil, "Folder": l.folder, "File": nil}
	if l.id == s.root {
		view["Sharing"] = object{"ShareID": s.volume["ShareID"]}
	}
	if l.file != nil {
		data["Type"] = 2
		file := object{"ActiveRevision": nil}
		for k, v := range l.file {
			file[k] = v
		}
		if l.active != nil {
			active := l.active.view()
			file["ActiveRevision"], file["TotalEncryptedSize"] = active, active["Size"]
		} else {
			data["State"] = 0
		}
		view["File"] = file
	}
	return view
}

// delete deletes l and everything in it
func (s *Server) delete(l *link) {
	for _, child := range s.links {
		if child.parent == l.id {
			s.delete(child)
		}
	}
	delete(s.links, l.id)
	s.addEvent(0, l)
}

func (s *Server) addEvent(eventType int, l *link) {
	event := object{"EventID": strconv.Itoa(len(s.events)), "EventType": eventType, "CreateTime": time.Now().Unix()}
	if l != nil {
		event["Link"] = object{"LinkID": l.id, "ParentLinkID": l.parent, "IsTrashed": l.trashed != 0, "IsShared": false}
	}
	s.events = append(s.events, event)
}
