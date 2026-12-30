package guest

import (
	"bufio"
	"fmt"
	"os"
	"os/exec"
	"os/user"
	"strconv"
	"strings"
	"syscall"
	"unicode"
)

// account is the user that a job runs as when the helper itself runs as root.
type account struct {
	name, home, shell string
	credential        syscall.Credential
}

func findAccount(name string) (*account, error) {
	u, err := user.Lookup(name)
	if err != nil {
		return nil, err
	}
	groups, err := u.GroupIds()
	if err != nil {
		return nil, fmt.Errorf("find the groups of %s: %w", name, err)
	}
	a := &account{name: u.Username, home: u.HomeDir, shell: "/bin/sh"}
	ids := make([]uint32, 0, len(groups)+2)
	for _, s := range append([]string{u.Uid, u.Gid}, groups...) {
		id, err := strconv.ParseUint(s, 10, 32)
		if err != nil {
			return nil, err
		}
		ids = append(ids, uint32(id))
	}
	a.credential = syscall.Credential{Uid: ids[0], Gid: ids[1], Groups: ids[2:]}

	f, err := os.Open("/etc/passwd")
	if err != nil {
		return nil, err
	}
	defer f.Close()
	for lines := bufio.NewScanner(f); lines.Scan(); {
		if p := strings.Split(lines.Text(), ":"); len(p) == 7 && p[0] == a.name && p[6] != "" {
			a.shell = p[6]
		}
	}
	return a, nil
}

// use makes cmd run as this user, with what a login would put into the environment
// and nothing of the helper's own.
func (a *account) use(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Credential: &a.credential}
	file, _ := os.ReadFile("/etc/environment")
	cmd.Env = append([]string{
		"PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin",
		"LANG=C.UTF-8",
	}, parseEnvironment(string(file))...)
	cmd.Env = append(cmd.Env, "HOME="+a.home, "USER="+a.name, "LOGNAME="+a.name, "SHELL="+a.shell)
}

// own gives a file to this user.
func (a *account) own(path string) error {
	return os.Lchown(path, int(a.credential.Uid), int(a.credential.Gid))
}

// parseEnvironment reads /etc/environment as pam_env(8) does.
func parseEnvironment(file string) []string {
	var env []string
	for line := range strings.Lines(file) {
		line = strings.TrimPrefix(strings.TrimSpace(line), "export ")
		name, value, ok := strings.Cut(line, "=")
		if !ok || strings.ContainsFunc(name, func(r rune) bool { return r != '_' && !unicode.IsLetter(r) && !unicode.IsDigit(r) }) {
			continue // a comment, most likely
		}
		if len(value) >= 2 && (value[0] == '"' || value[0] == '\'') && value[len(value)-1] == value[0] {
			value = value[1 : len(value)-1]
		}
		env = append(env, name+"="+value)
	}
	return env
}
