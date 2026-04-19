package ftpclient_test

import (
	"bufio"
	"fmt"
	"io"
	"net"
	"strings"
	"testing"

	ftp "github.com/TerminalJockey/ftpclient"
)

type stubServer struct {
	ln   net.Listener
	addr string
}

func newStubServer(t *testing.T) *stubServer {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	s := &stubServer{ln: ln, addr: ln.Addr().String()}
	go s.serve(t)
	return s
}

func (s *stubServer) serve(t *testing.T) {
	for {
		conn, err := s.ln.Accept()
		if err != nil {
			return
		}
		go s.handleConn(t, conn)
	}
}

func (s *stubServer) handleConn(_ *testing.T, conn net.Conn) {
	defer conn.Close()
	fmt.Fprint(conn, "220 Stub FTP ready\r\n")

	var pendingData chan<- string

	sc := bufio.NewScanner(conn)
	for sc.Scan() {
		line := sc.Text()

		if pendingData != nil {
			pendingData <- line
			pendingData = nil
			continue
		}

		parts := strings.SplitN(line, " ", 2)
		cmd := strings.ToUpper(parts[0])

		switch cmd {
		case "USER":
			fmt.Fprint(conn, "331 Password required\r\n")
		case "PASS":
			fmt.Fprint(conn, "230 Logged in\r\n")
		case "QUIT":
			fmt.Fprint(conn, "221 Bye\r\n")
			return
		case "PWD":
			fmt.Fprint(conn, "257 \"/home/user\" is current directory\r\n")
		case "CWD", "CDUP", "RMD":
			fmt.Fprint(conn, "250 OK\r\n")
		case "NOOP", "TYPE":
			fmt.Fprint(conn, "200 OK\r\n")
		case "SYST":
			fmt.Fprint(conn, "215 UNIX Type: L8\r\n")
		case "MKD":
			fmt.Fprint(conn, "257 Directory created\r\n")
		case "DELE":
			fmt.Fprint(conn, "250 Deleted\r\n")
		case "SIZE":
			fmt.Fprint(conn, "213 1234\r\n")
		case "RNFR":
			fmt.Fprint(conn, "350 Ready\r\n")
		case "RNTO":
			fmt.Fprint(conn, "250 Renamed\r\n")
		case "PASV":
			dl, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				fmt.Fprint(conn, "500 PASV fail\r\n")
				continue
			}
			host, portStr, _ := net.SplitHostPort(dl.Addr().String())
			port, _ := net.LookupPort("tcp", portStr)
			p1, p2 := port/256, port%256
			ip := strings.ReplaceAll(host, ".", ",")
			fmt.Fprintf(conn, "227 Entering Passive Mode (%s,%d,%d)\r\n", ip, p1, p2)

			ch := make(chan string, 1)
			pendingData = ch

			go func(ch <-chan string) {
				dc, err := dl.Accept()
				dl.Close()
				if err != nil {
					return
				}
				dataLine := <-ch
				dataCmd := strings.ToUpper(strings.SplitN(dataLine, " ", 2)[0])
				switch dataCmd {
				case "LIST", "NLST":
					fmt.Fprint(conn, "150 Here it comes\r\n")
					fmt.Fprint(dc, "file1.txt\r\nfile2.txt\r\n")
					dc.Close()
					fmt.Fprint(conn, "226 Transfer complete\r\n")
				case "RETR":
					fmt.Fprint(conn, "150 Opening\r\n")
					fmt.Fprint(dc, "hello world")
					dc.Close()
					fmt.Fprint(conn, "226 Transfer complete\r\n")
				case "STOR", "APPE":
					fmt.Fprint(conn, "150 Ready\r\n")
					io.Copy(io.Discard, dc)
					dc.Close()
					fmt.Fprint(conn, "226 Transfer complete\r\n")
				default:
					dc.Close()
				}
			}(ch)

		default:
			fmt.Fprintf(conn, "502 Unknown command %s\r\n", cmd)
		}
	}
}

func (s *stubServer) close() { s.ln.Close() }

func connect(t *testing.T) (*ftp.Client, *stubServer) {
	t.Helper()
	srv := newStubServer(t)
	c, err := ftp.Dial(srv.addr, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Login("user", "pass"); err != nil {
		t.Fatal(err)
	}
	return c, srv
}

func TestLogin(t *testing.T) {
	c, srv := connect(t)
	defer srv.close()
	defer c.Logout()
}

func TestPwd(t *testing.T) {
	c, srv := connect(t)
	defer srv.close()
	defer c.Logout()
	dir, err := c.Pwd()
	if err != nil {
		t.Fatal(err)
	}
	if dir != "/home/user" {
		t.Fatalf("expected /home/user, got %q", dir)
	}
}

func TestCwd(t *testing.T) {
	c, srv := connect(t)
	defer srv.close()
	defer c.Logout()
	if err := c.Cwd("/tmp"); err != nil {
		t.Fatal(err)
	}
}

func TestNoOp(t *testing.T) {
	c, srv := connect(t)
	defer srv.close()
	defer c.Logout()
	if err := c.NoOp(); err != nil {
		t.Fatal(err)
	}
}

func TestSystemType(t *testing.T) {
	c, srv := connect(t)
	defer srv.close()
	defer c.Logout()
	s, err := c.SystemType()
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(s, "UNIX") {
		t.Fatalf("unexpected system type: %q", s)
	}
}

func TestSize(t *testing.T) {
	c, srv := connect(t)
	defer srv.close()
	defer c.Logout()
	n, err := c.Size("file.txt")
	if err != nil {
		t.Fatal(err)
	}
	if n != 1234 {
		t.Fatalf("expected 1234, got %d", n)
	}
}

func TestRename(t *testing.T) {
	c, srv := connect(t)
	defer srv.close()
	defer c.Logout()
	if err := c.Rename("old.txt", "new.txt"); err != nil {
		t.Fatal(err)
	}
}

func TestDelete(t *testing.T) {
	c, srv := connect(t)
	defer srv.close()
	defer c.Logout()
	if err := c.Delete("file.txt"); err != nil {
		t.Fatal(err)
	}
}

func TestMkdir(t *testing.T) {
	c, srv := connect(t)
	defer srv.close()
	defer c.Logout()
	if err := c.Mkdir("newdir"); err != nil {
		t.Fatal(err)
	}
}

func TestDownload(t *testing.T) {
	c, srv := connect(t)
	defer srv.close()
	defer c.Logout()
	var buf strings.Builder
	if err := c.Download("file.txt", &buf); err != nil {
		t.Fatal(err)
	}
	if buf.String() != "hello world" {
		t.Fatalf("unexpected content: %q", buf.String())
	}
}

func TestUpload(t *testing.T) {
	c, srv := connect(t)
	defer srv.close()
	defer c.Logout()
	r := strings.NewReader("data to upload")
	if err := c.Upload("remote.txt", r); err != nil {
		t.Fatal(err)
	}
}

func TestList(t *testing.T) {
	c, srv := connect(t)
	defer srv.close()
	defer c.Logout()
	files, err := c.List("")
	if err != nil {
		t.Fatal(err)
	}
	if len(files) != 2 {
		t.Fatalf("expected 2 entries, got %d: %v", len(files), files)
	}
}
