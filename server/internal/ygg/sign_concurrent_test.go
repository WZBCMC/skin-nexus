package ygg

import (
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha1"
	"encoding/base64"
	"sync"
	"testing"
)

func ephemeralSigner(t testing.TB) *LocalSigner {
	t.Helper()
	k, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	s, err := NewSignerFromKey(k)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestConcurrentSignaturesAreScopedToExactValueAndKey(t *testing.T) {
	var wg sync.WaitGroup
	for _, s := range []*LocalSigner{ephemeralSigner(t), ephemeralSigner(t)} {
		for _, value := range []string{"dmFsdWUx", "dmFsdWUy"} {
			for range 12 {
				wg.Go(func() {
					encoded, err := s.SignValue(value)
					if err != nil {
						t.Error(err)
						return
					}
					sig, err := base64.StdEncoding.DecodeString(encoded)
					if err != nil {
						t.Error(err)
						return
					}
					sum := sha1.Sum([]byte(value))
					if err := rsa.VerifyPKCS1v15(&s.key.PublicKey, crypto.SHA1, sum[:], sig); err != nil {
						t.Error(err)
					}
				})
			}
		}
	}
	wg.Wait()
}

func BenchmarkSignSameValueParallel(b *testing.B) {
	s := ephemeralSigner(b)
	for _, bench := range []struct {
		name string
		sign func(string) (string, error)
	}{{"Individual", s.sign}, {"Coalesced", s.SignValue}} {
		b.Run(bench.name, func(b *testing.B) {
			b.RunParallel(func(pb *testing.PB) {
				for pb.Next() {
					if _, err := bench.sign("dmFsdWUx"); err != nil {
						b.Error(err)
						return
					}
				}
			})
		})
	}
}
