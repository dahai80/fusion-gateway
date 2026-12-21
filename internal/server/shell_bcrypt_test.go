package server

import (
    "os"
    "testing"

    "golang.org/x/crypto/bcrypt"
)

func TestMain(m *testing.M) {
    shellPasswordHasher = func(password string) (string, error) {
        hash, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.MinCost)
        if err != nil {
            return "", err
        }
        return string(hash), nil
    }
    os.Exit(m.Run())
}

func TestHashShellPasswordUsesDefaultCost(t *testing.T) {
    hash, err := hashShellPassword("test-password")
    if err != nil {
        t.Fatalf("hash password: %v", err)
    }
    cost, err := bcrypt.Cost([]byte(hash))
    if err != nil {
        t.Fatalf("read bcrypt cost: %v", err)
    }
    if cost != bcrypt.DefaultCost {
        t.Fatalf("production bcrypt cost = %d, want %d", cost, bcrypt.DefaultCost)
    }
}
