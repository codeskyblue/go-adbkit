package adb

import (
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"
)

// GetPackages gets the list of packages installed on the device
func (d *Device) GetPackages() ([]string, error) {
	conn, err := d.Shell("pm list packages")
	if err != nil {
		return nil, err
	}
	defer conn.Close()

	data, err := ReadAllFromConn(conn)
	if err != nil {
		return nil, err
	}

	lines := strings.Split(string(data), "\n")
	packages := make([]string, 0, len(lines))
	for _, line := range lines {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "package:") {
			pkg := strings.TrimPrefix(line, "package:")
			packages = append(packages, pkg)
		}
	}
	return packages, nil
}

// ClearPackageData clears the data of an application package
func (d *Device) ClearPackageData(pkg string) (bool, error) {
	_, err := d.RunCommand(fmt.Sprintf("pm clear %s", pkg))
	if err != nil {
		return false, err
	}
	return true, nil
}

// InstallProgress reports how much of the package has been streamed to the
// device. Total is the package size in bytes.
type InstallProgress struct {
	Sent  int64
	Total int64
}

// InstallProgressFunc receives throttled install progress updates. The final
// update always has Sent == Total, even when the device later rejects the
// package.
type InstallProgressFunc func(InstallProgress)

// installProgressInterval throttles progress callbacks so a fast copy does not
// emit an update per read.
const installProgressInterval = 100 * time.Millisecond

// Install installs an APK file to the device.
func (d *Device) Install(apkPath string) (bool, error) {
	return d.InstallWithProgress(apkPath, nil)
}

// InstallWithProgress installs an APK file and reports how many package bytes
// have been streamed to the device. Reaching Total only means the transfer
// finished; the package manager still verifies and commits the install, and a
// rejected package is reported through the returned error.
func (d *Device) InstallWithProgress(apkPath string, onProgress InstallProgressFunc) (bool, error) {
	// Check if abb_exec feature is available
	hasAbbExec, err := d.hasAbbExecFeature()
	if err != nil {
		// If we can't check features, try traditional method
		return d.installUsingPush(apkPath, onProgress)
	}

	if hasAbbExec {
		// Use modern abb_exec method (faster, no intermediate file)
		return d.installUsingAbbExec(apkPath, onProgress)
	}

	// Fall back to traditional push + install method
	return d.installUsingPush(apkPath, onProgress)
}

// progressReader reports read progress while a package streams to the device.
type progressReader struct {
	r        io.Reader
	total    int64
	sent     int64
	lastSent int64
	lastAt   time.Time
	report   InstallProgressFunc
}

func newProgressReader(r io.Reader, total int64, report InstallProgressFunc) *progressReader {
	p := &progressReader{r: r, total: total, lastAt: time.Now(), report: report}
	p.reportProgress(true)
	return p
}

func (p *progressReader) Read(b []byte) (int, error) {
	n, err := p.r.Read(b)
	p.sent += int64(n)
	if err == io.EOF {
		p.reportProgress(true)
	} else {
		p.reportProgress(false)
	}
	return n, err
}

func (p *progressReader) reportProgress(force bool) {
	if p.report == nil {
		return
	}
	if !force {
		if p.sent == p.lastSent || time.Since(p.lastAt) < installProgressInterval {
			return
		}
	}
	p.lastSent = p.sent
	p.lastAt = time.Now()
	p.report(InstallProgress{Sent: p.sent, Total: p.total})
}

// hasAbbExecFeature checks if the device supports abb_exec feature
func (d *Device) hasAbbExecFeature() (bool, error) {
	return d.HasFeature("abb_exec")
}

// abbExecInstallCommand builds the abb_exec service name for a streaming
// install. abb_exec separates its arguments with NUL bytes (ABB_ARG_DELIMETER
// in adb), not spaces; space-separated arguments make adbd look for a service
// that does not exist.
func abbExecInstallCommand(size int64) string {
	return fmt.Sprintf("abb_exec:package\x00install\x00-r\x00-S\x00%d", size)
}

// installUsingAbbExec installs APK using the abb_exec feature (streaming install)
func (d *Device) installUsingAbbExec(apkPath string, onProgress InstallProgressFunc) (bool, error) {
	// Open the local APK file
	file, err := os.Open(apkPath)
	if err != nil {
		return false, err
	}
	defer file.Close()

	// Get file size
	fileInfo, err := file.Stat()
	if err != nil {
		return false, err
	}

	cmd := abbExecInstallCommand(fileInfo.Size())

	// Create transport and send command
	transport, err := d.Transport()
	if err != nil {
		return false, err
	}
	defer transport.Close()

	if _, err := transport.Write([]byte(fmt.Sprintf("%04x%s", len(cmd), cmd))); err != nil {
		return false, err
	}

	// Check if command was accepted
	reply := make([]byte, 4)
	if _, err := io.ReadFull(transport, reply); err != nil {
		return false, err
	}

	if string(reply) != StatusOkay {
		msg, _ := readLengthPrefixed(transport)
		return false, fmt.Errorf("abb_exec command failed: %s", string(msg))
	}

	// Stream the APK content
	reader := newProgressReader(file, fileInfo.Size(), onProgress)
	_, err = io.Copy(transport, reader)
	if err != nil {
		return false, err
	}

	// Read the response
	data, err := io.ReadAll(transport)
	if err != nil {
		return false, err
	}

	return pmResult("adb install", string(data))
}

// pmResult interprets the output of a package manager command. A rejected
// install still exits with status 0, so the device's "Failure [...]" line is
// the only place the reason lives; returning it verbatim as the error lets
// callers show why the package was refused without duplicating the wording.
func pmResult(operation, output string) (bool, error) {
	trimmed := strings.TrimSpace(output)
	if strings.Contains(trimmed, "Success") {
		return true, nil
	}
	if trimmed == "" {
		return false, fmt.Errorf("%s failed: no output from device", operation)
	}
	return false, errors.New(trimmed)
}

// installUsingPush installs APK using traditional push + pm install method
func (d *Device) installUsingPush(apkPath string, onProgress InstallProgressFunc) (bool, error) {
	// Open the local APK file
	file, err := os.Open(apkPath)
	if err != nil {
		return false, err
	}
	defer file.Close()

	fileInfo, err := file.Stat()
	if err != nil {
		return false, err
	}

	// Push to temporary location on device
	tempPath := "/data/local/tmp/install.apk"
	reader := newProgressReader(file, fileInfo.Size(), onProgress)
	err = d.Push(reader, tempPath, 0644)
	if err != nil {
		return false, err
	}

	// Install using pm install
	output, err := d.RunCommand(fmt.Sprintf("pm install -r %s", tempPath))
	if err != nil {
		return false, err
	}

	// Clean up
	d.RunCommand(fmt.Sprintf("rm -f %s", tempPath))

	return pmResult("adb install", output)
}

// InstallRemote installs an APK that's already on the device
func (d *Device) InstallRemote(apkPath string) (bool, error) {
	cmd := fmt.Sprintf("shell:pm install -r %s", apkPath)
	data, err := d.executeTransportCommandWithResponse(cmd)
	if err != nil {
		return false, err
	}
	output := strings.TrimSpace(string(data))
	d.Shell(fmt.Sprintf("rm -f %s", apkPath))
	return pmResult("adb install", output)
}

// Uninstall uninstalls a package from the device
func (d *Device) Uninstall(pkg string) (bool, error) {
	cmd := fmt.Sprintf("shell:pm uninstall %s", pkg)
	data, err := d.executeTransportCommandWithResponse(cmd)
	if err != nil {
		return false, err
	}
	return pmResult("adb uninstall", string(data))
}

// IsInstalled checks if a package is installed
func (d *Device) IsInstalled(pkg string) (bool, error) {
	cmd := fmt.Sprintf("shell:pm path %s", pkg)
	data, err := d.executeTransportCommandWithResponse(cmd)
	if err != nil {
		return false, err
	}
	return strings.Contains(string(data), "package:"), nil
}
