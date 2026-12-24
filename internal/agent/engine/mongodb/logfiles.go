package mongodb

import "errors"

// LogFile is mongod's systemLog.path (docs/log-collection.md 3.2); an error when mongod logs to
// syslog or standard output instead.
func (e *Engine) LogFile() (string, error) {
	c, err := e.conf()
	if err != nil {
		return "", err
	}
	if c.LogPath == "" {
		return "", errors.New("mongod.conf has no systemLog.path")
	}
	return c.LogPath, nil
}
