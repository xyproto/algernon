package permissionsqlite

import (
	"crypto/rand"
	"encoding/base64"
	"errors"
	"net/http"
	"strconv"
	"time"

	"github.com/xyproto/cookie/v2"
)

var errEmptyCookieSecret = errors.New("the cookie secret is empty")

func randomString(length int, allowed string) string {
	limit := 256 - 256%len(allowed)
	b := make([]byte, length)
	var buf [1]byte
	for i := range b {
		for {
			rand.Read(buf[:])
			if int(buf[0]) < limit {
				b[i] = allowed[int(buf[0])%len(allowed)]
				break
			}
		}
	}
	return string(b)
}

func newCookieSecret() string {
	return randomString(30, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789")
}

func newConfirmationCode(length int) string {
	return randomString(length, "abcdefghijklmnopqrstuvwxyz")
}

func setUserCookie(w http.ResponseWriter, username string, age int64, cookieSecret string, secure bool) error {
	if cookieSecret == "" {
		return errEmptyCookieSecret
	}
	value := base64.StdEncoding.EncodeToString([]byte(username))
	timestamp := strconv.FormatInt(time.Now().Unix(), 10)
	expires := time.Unix(2147483647, 0)
	if age != 0 {
		expires = time.Unix(time.Now().Unix()+age, 0)
	}
	http.SetCookie(w, &http.Cookie{
		Name:     "user",
		Value:    value + "|" + timestamp + "|" + cookie.Signature(cookieSecret, []byte(value), timestamp),
		Path:     "/",
		Expires:  expires,
		Secure:   secure,
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
	})
	return nil
}

// SetSecureCookies sets the Secure flag on user cookies, so that they are only sent over HTTPS.
func (state *UserState) SetSecureCookies(enabled bool) {
	state.secureCookies = enabled
}
