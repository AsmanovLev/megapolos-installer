package steps

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"syscall"
	"time"
)

// apiQuery — POST GraphQL к локальному API ядра (короткий таймаут 15с).
// Авторизация — заголовок `token` (НЕ Authorization: Bearer).
// Возвращает data; errors из ответа превращаются в error.
func apiQuery(c *Ctx, token, query string, variables map[string]any) (json.RawMessage, error) {
	return apiQueryTimeout(c, token, query, variables, 15*time.Second)
}

// apiQueryLong — вариант для ТЯЖЁЛЫХ мутаций (createConfiguratedInstance,
// updateNode): внутри них ядро синхронно запускает ansible (deploy_native +
// reconcile СУБД) — это минуты, а не секунды. Короткий таймаут + ретрай
// приводил к тому, что клиент отваливался, повторял мутацию, а сервер
// продолжал работать — накладывались ansible-прогоны (CPU ядра 60%+),
// и установка падала с "context deadline exceeded". Здесь НЕ ретраим:
// одну мутацию запускаем один раз, но даём ей завершиться.
func apiQueryLong(c *Ctx, token, query string, variables map[string]any) (json.RawMessage, error) {
	return apiQueryTimeout(c, token, query, variables, 60*time.Minute)
}

// apiQueryTimeout — базовый вызов с заданным таймаутом.
func apiQueryTimeout(c *Ctx, token, query string, variables map[string]any, timeout time.Duration) (json.RawMessage, error) {
	body, err := json.Marshal(map[string]any{"query": query, "variables": variables})
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(c, timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://127.0.0.1:5100/", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("token", token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	var parsed struct {
		Data   json.RawMessage `json:"data"`
		Errors []struct {
			Message string `json:"message"`
		} `json:"errors"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return nil, fmt.Errorf("API ответ не JSON (HTTP %d): %.200s", resp.StatusCode, raw)
	}
	if len(parsed.Errors) > 0 {
		return nil, fmt.Errorf("API errors: %s", parsed.Errors[0].Message)
	}
	return parsed.Data, nil
}

// apiQueryWait — apiQuery с ожиданием поднятия API: после старта сервиса
// JWT печатается в лог раньше, чем GraphQL начинает слушать :5100.
// Ретраим только сетевые ошибки (connect refused и т.п.), до ~2 минут.
func apiQueryWait(c *Ctx, w io.Writer, token, query string, variables map[string]any) (json.RawMessage, error) {
	var last error
	for i := 0; i < 40; i++ {
		data, err := apiQuery(c, token, query, variables)
		if err == nil {
			return data, nil
		}
		var netErr net.Error
		if !errors.As(err, &netErr) && !errors.Is(err, syscall.ECONNREFUSED) {
			return nil, err // логическая ошибка API — не ретраим
		}
		last = err
		if i == 0 {
			fmt.Fprintln(w, "API ещё не слушает :5100 — жду…")
		}
		select {
		case <-c.Done():
			return nil, c.Err()
		case <-time.After(3 * time.Second):
		}
	}
	return nil, last
}

// baseDomainStep: базовый домен инстансов (<instance>-<role>.<baseDomain>).
// Издатель сертификата определяется isPublic домена и явным
// useInternalCertificates: публичные — Let's Encrypt, приватные/offline — CA.
func baseDomainStep() Step {
	return StepFunc{
		N: "base-domain", D: []string{"token"},
		DetectF: func(c *Ctx) (bool, string) {
			if c.O.Token == "" {
				return false, ""
			}
			found, err := domainExists(c, c.O.Token, c.O.BaseDomain)
			if err == nil && found {
				return true, "домен " + c.O.BaseDomain + " уже есть"
			}
			return false, ""
		},
		RunF: func(c *Ctx, w io.Writer) error {
			found, err := domainExists(c, c.O.Token, c.O.BaseDomain)
			if err != nil {
				return fmt.Errorf("getAllDomain: %w", err)
			}
			if found {
				fmt.Fprintf(w, "домен %s уже существует — пропускаю\n", c.O.BaseDomain)
				return nil
			}
			data, err := apiQueryWait(c, w, c.O.Token,
				"mutation CreateDomain($values: DomainInput!) { createDomain(values: $values) { id name isBaseDomain } }",
				map[string]any{"values": map[string]any{
					"name":         c.O.BaseDomain,
					"isBaseDomain": true,
					"scope":        domainScopeForBase(c.O.BaseDomain),
					"kind":         "root",
					"isPublic":     !isLocalBaseDomain(c.O.BaseDomain),
				}})
			if err != nil {
				return fmt.Errorf("createDomain: %w", err)
			}
			fmt.Fprintf(w, "базовый домен %s добавлен: %s\n", c.O.BaseDomain, data)
			fmt.Fprintf(w, "DNS: настрой wildcard *.%s → IP этой машины (или /etc/hosts).\n", c.O.BaseDomain)
			fmt.Fprintf(w, "Сертификаты: внутренние (Megapolos CA) при useInternalCertificates, иначе Let's Encrypt; CA можно скачать из GUI.\n")
			return nil
		},
	}
}

// isLocalBaseDomain — базовый домен в локальной плоскости (megapolos.local)
// не должен создаваться как global/public корень.
func isLocalBaseDomain(name string) bool {
	return strings.EqualFold(strings.TrimSpace(name), "megapolos.local")
}

func domainScopeForBase(name string) string {
	if isLocalBaseDomain(name) {
		return "local"
	}
	return "global"
}

// domainExists — есть ли домен с таким именем.
func domainExists(c *Ctx, token, name string) (bool, error) {
	data, err := apiQueryWait(c, io.Discard, token, "{ getAllDomain { id name } }", nil)
	if err != nil {
		return false, err
	}
	var parsed struct {
		GetAllDomain []struct {
			Name string `json:"name"`
		} `json:"getAllDomain"`
	}
	if err := json.Unmarshal(data, &parsed); err != nil {
		return false, err
	}
	for _, d := range parsed.GetAllDomain {
		if d.Name == name {
			return true, nil
		}
	}
	return false, nil
}
