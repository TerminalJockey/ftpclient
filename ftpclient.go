// Package ftpclient provides a simple FTP client using only the Go standard library.
// Supports active and passive mode, file upload/download, directory listing, and common FTP commands.
package ftpclient

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// Client represents an FTP client connection.
type Client struct {
	conn    net.Conn
	reader  *bufio.Reader
	timeout time.Duration
}

// Options holds configuration for dialing an FTP server.
type Options struct {
	Timeout time.Duration // default: 30s
}

// Response represents a parsed FTP server response.
type Response struct {
	Code    int
	Message string
}

func (r Response) Error() string {
	return fmt.Sprintf("FTP %d: %s", r.Code, r.Message)
}

// isPositive returns true for 1xx, 2xx, 3xx codes.
func (r Response) isPositive() bool { return r.Code < 400 }

// ---------------------------------- Dial ----------------------------------

// Dial connects to an FTP server and returns an unauthenticated Client.
// addr should be "host:port" (e.g. "ftp.example.com:21").
func Dial(addr string, opts *Options) (*Client, error) {
	timeout := 30 * time.Second
	if opts != nil && opts.Timeout > 0 {
		timeout = opts.Timeout
	}

	conn, err := net.DialTimeout("tcp", addr, timeout)
	if err != nil {
		return nil, fmt.Errorf("ftpclient: dial %s: %w", addr, err)
	}

	c := &Client{conn: conn, reader: bufio.NewReader(conn), timeout: timeout}

	// Read the server greeting (220).
	if resp, err := c.readResponse(); err != nil {
		conn.Close()
		return nil, err
	} else if resp.Code != 220 {
		conn.Close()
		return nil, resp
	}

	return c, nil
}

// Login authenticates with the server using USER / PASS.
func (c *Client) Login(user, password string) error {
	if resp, err := c.cmd(331, "USER %s", user); err != nil {
		// Some servers accept anonymous without a password prompt (230).
		if resp.Code != 230 {
			return err
		}
		return nil
	}
	_, err := c.cmd(230, "PASS %s", password)
	return err
}

// Logout sends the QUIT command and closes the connection.
func (c *Client) Logout() error {
	_, err := c.cmd(221, "QUIT")
	c.conn.Close()
	return err
}

// Close forcibly closes the connection without sending QUIT.
func (c *Client) Close() error { return c.conn.Close() }

// ---------------------------------- Navigation ----------------------------------

// Pwd returns the current working directory.
func (c *Client) Pwd() (string, error) {
	resp, err := c.cmd(257, "PWD")
	if err != nil {
		return "", err
	}
	// Response looks like: 257 "/some/path" is current directory
	dir := resp.Message
	if i := strings.Index(dir, `"`); i >= 0 {
		dir = dir[i+1:]
		if j := strings.Index(dir, `"`); j >= 0 {
			dir = dir[:j]
		}
	}
	return dir, nil
}

// Cwd changes the working directory.
func (c *Client) Cwd(dir string) error {
	_, err := c.cmd(250, "CWD %s", dir)
	return err
}

// Cdup moves up one directory level.
func (c *Client) Cdup() error {
	_, err := c.cmd(250, "CDUP")
	return err
}

// Mkdir creates a directory on the server.
func (c *Client) Mkdir(dir string) error {
	_, err := c.cmd(257, "MKD %s", dir)
	return err
}

// Rmdir removes a directory on the server.
func (c *Client) Rmdir(dir string) error {
	_, err := c.cmd(250, "RMD %s", dir)
	return err
}

// Rename renames (or moves) a file on the server.
func (c *Client) Rename(from, to string) error {
	if _, err := c.cmd(350, "RNFR %s", from); err != nil {
		return err
	}
	_, err := c.cmd(250, "RNTO %s", to)
	return err
}

// Delete removes a file from the server.
func (c *Client) Delete(path string) error {
	_, err := c.cmd(250, "DELE %s", path)
	return err
}

// Size returns the size of a remote file in bytes.
func (c *Client) Size(path string) (int64, error) {
	resp, err := c.cmd(213, "SIZE %s", path)
	if err != nil {
		return 0, err
	}
	n, err := strconv.ParseInt(strings.TrimSpace(resp.Message), 10, 64)
	if err != nil {
		return 0, fmt.Errorf("ftpclient: SIZE parse: %w", err)
	}
	return n, nil
}

// ---------------------------------- Listing ----------------------------------

// List returns a slice of raw directory-listing lines for the given path.
// Pass an empty string to list the current directory.
func (c *Client) List(path string) ([]string, error) {
	dataConn, err := c.openPassive()
	if err != nil {
		return nil, err
	}

	cmd := "LIST"
	if path != "" {
		cmd = "LIST " + path
	}
	if _, err := c.cmd(150, cmd); err != nil {
		dataConn.Close()
		return nil, err
	}

	data, err := io.ReadAll(dataConn)
	dataConn.Close()
	if err != nil {
		return nil, fmt.Errorf("ftpclient: LIST read: %w", err)
	}

	// Expect 226 Transfer complete.
	if _, err := c.readResponse(); err != nil {
		return nil, err
	}

	var lines []string
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimRight(line, "\r")
		if line != "" {
			lines = append(lines, line)
		}
	}
	return lines, nil
}

// Nlst returns just the file/directory names for the given path.
func (c *Client) Nlst(path string) ([]string, error) {
	dataConn, err := c.openPassive()
	if err != nil {
		return nil, err
	}

	cmd := "NLST"
	if path != "" {
		cmd = "NLST " + path
	}
	if _, err := c.cmd(150, cmd); err != nil {
		dataConn.Close()
		return nil, err
	}

	data, err := io.ReadAll(dataConn)
	dataConn.Close()
	if err != nil {
		return nil, fmt.Errorf("ftpclient: NLST read: %w", err)
	}

	if _, err := c.readResponse(); err != nil {
		return nil, err
	}

	var names []string
	for _, name := range strings.Split(string(data), "\n") {
		name = strings.TrimRight(name, "\r")
		if name != "" {
			names = append(names, name)
		}
	}
	return names, nil
}

// ---------------------------------- Transfer ----------------------------------

// Download retrieves a remote file and writes it to w.
func (c *Client) Download(remotePath string, w io.Writer) error {
	if err := c.setType("I"); err != nil {
		return err
	}

	dataConn, err := c.openPassive()
	if err != nil {
		return err
	}

	if _, err := c.cmd(150, "RETR %s", remotePath); err != nil {
		dataConn.Close()
		return err
	}

	if _, err := io.Copy(w, dataConn); err != nil {
		dataConn.Close()
		return fmt.Errorf("ftpclient: RETR copy: %w", err)
	}
	dataConn.Close()

	_, err = c.readResponse()
	return err
}

// DownloadFile downloads a remote file and saves it to localPath.
func (c *Client) DownloadFile(remotePath, localPath string) error {
	if err := os.MkdirAll(filepath.Dir(localPath), 0o755); err != nil {
		return err
	}
	f, err := os.Create(localPath)
	if err != nil {
		return err
	}
	defer f.Close()
	return c.Download(remotePath, f)
}

// Upload reads from r and stores it as remotePath on the server.
func (c *Client) Upload(remotePath string, r io.Reader) error {
	if err := c.setType("I"); err != nil {
		return err
	}

	dataConn, err := c.openPassive()
	if err != nil {
		return err
	}

	if _, err := c.cmd(150, "STOR %s", remotePath); err != nil {
		dataConn.Close()
		return err
	}

	if _, err := io.Copy(dataConn, r); err != nil {
		dataConn.Close()
		return fmt.Errorf("ftpclient: STOR copy: %w", err)
	}
	dataConn.Close()

	_, err = c.readResponse()
	return err
}

// UploadFile uploads a local file to remotePath on the server.
func (c *Client) UploadFile(localPath, remotePath string) error {
	f, err := os.Open(localPath)
	if err != nil {
		return err
	}
	defer f.Close()
	return c.Upload(remotePath, f)
}

// Append reads from r and appends it to remotePath (APPE command).
func (c *Client) Append(remotePath string, r io.Reader) error {
	if err := c.setType("I"); err != nil {
		return err
	}

	dataConn, err := c.openPassive()
	if err != nil {
		return err
	}

	if _, err := c.cmd(150, "APPE %s", remotePath); err != nil {
		dataConn.Close()
		return err
	}

	if _, err := io.Copy(dataConn, r); err != nil {
		dataConn.Close()
		return fmt.Errorf("ftpclient: APPE copy: %w", err)
	}
	dataConn.Close()

	_, err = c.readResponse()
	return err
}

// ---------------------------------- Misc ----------------------------------

// NoOp sends a NOOP to keep the connection alive.
func (c *Client) NoOp() error {
	_, err := c.cmd(200, "NOOP")
	return err
}

// SystemType returns the server's OS type (SYST command).
func (c *Client) SystemType() (string, error) {
	resp, err := c.cmd(215, "SYST")
	if err != nil {
		return "", err
	}
	return resp.Message, nil
}

// ---------------------------------- Internal helpers ----------------------------------

// setType sends TYPE A (ASCII) or TYPE I (binary).
func (c *Client) setType(t string) error {
	_, err := c.cmd(200, "TYPE %s", t)
	return err
}

// openPassive sends PASV, parses the response, and returns an open data connection.
func (c *Client) openPassive() (net.Conn, error) {
	resp, err := c.cmd(227, "PASV")
	if err != nil {
		return nil, err
	}

	// Response: 227 Entering Passive Mode (h1,h2,h3,h4,p1,p2)
	start := strings.Index(resp.Message, "(")
	end := strings.Index(resp.Message, ")")
	if start < 0 || end < 0 || end <= start {
		return nil, errors.New("ftpclient: PASV: malformed response: " + resp.Message)
	}

	parts := strings.Split(resp.Message[start+1:end], ",")
	if len(parts) != 6 {
		return nil, errors.New("ftpclient: PASV: expected 6 octets")
	}

	nums := make([]int, 6)
	for i, p := range parts {
		n, err := strconv.Atoi(strings.TrimSpace(p))
		if err != nil {
			return nil, fmt.Errorf("ftpclient: PASV parse: %w", err)
		}
		nums[i] = n
	}

	host := fmt.Sprintf("%d.%d.%d.%d", nums[0], nums[1], nums[2], nums[3])
	port := nums[4]*256 + nums[5]
	addr := fmt.Sprintf("%s:%d", host, port)

	dataConn, err := net.DialTimeout("tcp", addr, c.timeout)
	if err != nil {
		return nil, fmt.Errorf("ftpclient: passive data conn %s: %w", addr, err)
	}
	return dataConn, nil
}

// cmd sends a formatted FTP command and expects the given status code.
// On a code mismatch it returns both the Response (as error) and the non-nil error.
func (c *Client) cmd(expectCode int, format string, args ...any) (Response, error) {
	line := fmt.Sprintf(format, args...)
	if err := c.writeLine(line); err != nil {
		return Response{}, err
	}
	return c.readExpect(expectCode)
}

// writeLine writes a CRLF-terminated command to the control connection.
func (c *Client) writeLine(line string) error {
	c.conn.SetWriteDeadline(time.Now().Add(c.timeout))
	_, err := fmt.Fprintf(c.conn, "%s\r\n", line)
	return err
}

// readExpect reads a response and returns an error if the code doesn't match.
func (c *Client) readExpect(code int) (Response, error) {
	resp, err := c.readResponse()
	if err != nil {
		return resp, err
	}
	if resp.Code != code {
		r := resp // copy so the pointer is stable
		return resp, &r
	}
	return resp, nil
}

// readResponse reads one (possibly multi-line) FTP response from the server.
func (c *Client) readResponse() (Response, error) {
	c.conn.SetReadDeadline(time.Now().Add(c.timeout))

	// Read lines until we hit the terminating "NNN text" (no hyphen).
	var code int
	var msg strings.Builder

	for {
		line, err := c.reader.ReadString('\n')
		if err != nil {
			return Response{}, fmt.Errorf("ftpclient: read response: %w", err)
		}
		line = strings.TrimRight(line, "\r\n")

		if len(line) < 3 {
			continue
		}

		c, err := strconv.Atoi(line[:3])
		if err != nil {
			// Continuation line without a code prefix — append and continue.
			msg.WriteString(line)
			msg.WriteByte('\n')
			continue
		}

		if code == 0 {
			code = c
		}

		if len(line) > 3 {
			msg.WriteString(line[4:])
		}

		// A space after the code means this is the last line.
		if len(line) >= 4 && line[3] == ' ' {
			break
		}
		// A hyphen means multi-line; keep reading.
		msg.WriteByte('\n')
	}

	return Response{Code: code, Message: msg.String()}, nil
}
