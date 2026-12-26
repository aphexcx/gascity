package agent

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"unicode/utf8"

	"github.com/gastownhall/gascity/internal/mailrelay/envelope"
	"github.com/gastownhall/gascity/internal/mailrelay/relay"
)

// Files ride a relay mail at the end of its sealed body, as a text block
// bound to the mail's id:
//
//	-----BEGIN GC-MAIL-RELAY FILES <id>-----
//	<one sentence for a receiver that does not save files>
//	file <size> <sha256> <name>
//	<base64, 76-character lines>
//	-----END GC-MAIL-RELAY FILES <id>-----
//
// The signature and the seal cover the block like the rest of the body, so
// the relay sees only the sealed length. An agent that takes files saves each
// one and files the body with their paths instead of the block; an older
// agent files the block as text, which a reader can decode by hand. The
// sender picks the id at random when it seals, so no body text can name a
// live block, and a block quoted from another mail stays text.
const (
	filesBegin = "-----BEGIN GC-MAIL-RELAY FILES "
	filesEnd   = "-----END GC-MAIL-RELAY FILES "
	markerTail = "-----"
	fileLine   = "file "
	// base64Width is the length of a full base64 line in a files block.
	base64Width = 76
	// maxFiles bounds how many files one mail carries.
	maxFiles = 16
	// maxFileName bounds a file name in bytes, the usual name limit of a
	// file system.
	maxFileName = 255
	// filesDir is the folder under the state folder where received files land.
	filesDir = "files"
	// partialPrefix names a mail's folder while its files are written.
	partialPrefix = ".partial-"
	// unnamedFile is the saved name of a file whose sent name is unfit or
	// refused by the volume.
	unnamedFile = "file"

	// fileRewriteRoom is the room, in bytes, the sending agent keeps free in
	// a mail's body for each file it carries. The receiving agent puts a
	// line naming the saved file's full path, its size and its sha256 in
	// place of the file's entry, and that line may be the longer: the room
	// keeps the filed body within the store's limit for a receiving state
	// folder path of up to rewriteStateDir bytes.
	fileRewriteRoom = 256
	// rewriteStateDir is the longest receiving state folder path, in bytes,
	// that fileRewriteRoom covers. The receiver's line is longer than the
	// entry, whose base64 it also drops, by at most the state folder's path,
	// "/files", the sender city id, the mail's folder name, the file's
	// number and the words around them. unnamedFile in place of a shorter
	// name the volume refused adds at most 3 more; the sending agent's ids
	// leave 9 of maxRewriteFolder free.
	rewriteStateDir = fileRewriteRoom - len("/"+filesDir) - maxSenderCity - maxRewriteFolder - maxFileNumber - rewriteWords
	// maxSenderCity is the longest relay city id; the sender's id names the
	// folder its files are saved in.
	maxSenderCity = 40
	// maxRewriteFolder is the longest folder name of a mail the sending
	// agent sends: its own 26-character id, or at most a digest.
	maxRewriteFolder = len("id-") + 32
	// maxFileNumber is the length of the largest file number, maxFiles.
	maxFileNumber = 2
	// rewriteWords is what the receiver's line for a file has around the
	// path, size and sha256 ("- ", " (", " bytes, sha256 ", ")\n" and the
	// path's four separators), less what the entry has around the size,
	// sha256 and name ("file ", two spaces and a newline).
	rewriteWords = len("- ") + len(" (") + len(" bytes, sha256 ") + len(")\n") + 4 - len(fileLine) - 3
)

// attachment is one file a mail carries. size is the length the block
// states; it equals len(data) once the file is read.
type attachment struct {
	name string
	size int
	sum  [sha256.Size]byte
	data []byte
}

// filesRefusal is why the receiving agent saved none of a mail's files. code
// goes to the log, sentence to the delivered body; file names the file the
// refusal is about, when there is one.
type filesRefusal struct {
	code, sentence string
	file           *attachment
	declaredSum    string
}

// nameFault returns why a file name may not travel or be saved as given, or
// "" when it may.
func nameFault(name string) string {
	switch {
	case name == "":
		return "it is empty"
	case name == "." || name == "..":
		return "it names a folder"
	case len(name) > maxFileName:
		return fmt.Sprintf("it is over %d bytes", maxFileName)
	case !utf8.ValidString(name):
		return "it is not UTF-8"
	case strings.ContainsFunc(name, controlCharacter):
		return "it holds a control character"
	case strings.ContainsAny(name, `/\`):
		return "it holds a slash or a backslash"
	}
	return ""
}

// encodedLen is the length of n bytes in a files block: base64 in lines of
// base64Width characters, each ending in a newline.
func encodedLen(n int) int {
	b := base64.StdEncoding.EncodedLen(n)
	return b + (b+base64Width-1)/base64Width
}

// fileCount names a count of files in a sentence.
func fileCount(n int) string {
	if n == 1 {
		return "1 file"
	}
	return strconv.Itoa(n) + " files"
}

// carryFiles returns the body text followed by the files block for the mail
// id. Each attachment's base64 is written from its data; the "file" line
// states its size.
func carryFiles(text, id string, files []attachment) string {
	var b strings.Builder
	b.WriteString(text)
	b.WriteString("\n")
	b.WriteString(filesBegin + id + markerTail + "\n")
	fmt.Fprintf(&b, "This mail carries %s. The mail relay agent that received it did not save them, so each follows in base64 after a line with its size, sha256 and name: decode it with base64 -d and check the sha256.\n", fileCount(len(files)))
	for _, f := range files {
		fmt.Fprintf(&b, "%s%d %x %s\n", fileLine, f.size, f.sum, f.name)
		enc := base64.StdEncoding.EncodeToString(f.data)
		for len(enc) > 0 {
			n := min(base64Width, len(enc))
			b.WriteString(enc[:n])
			b.WriteString("\n")
			enc = enc[n:]
		}
	}
	b.WriteString(filesEnd + id + markerTail + "\n")
	return b.String()
}

// withFiles returns the body to seal for the mail id: the text alone, or the
// text followed by the files at paths. It checks every file before it reads
// one, and refuses the whole mail in one sentence when any file cannot go.
func withFiles(text, id string, paths []string) (string, error) {
	if len(paths) == 0 {
		return text, nil
	}
	if len(paths) > maxFiles {
		return "", fmt.Errorf("%w: it names %d files and a relay mail carries at most %d", errUnfitMail, len(paths), maxFiles)
	}
	names, sizes := make([]string, len(paths)), make([]int64, len(paths))
	for i, path := range paths {
		name := filepath.Base(path)
		if fault := nameFault(name); fault != "" {
			return "", fmt.Errorf("%w: the file name %q is unfit to send: %s", errUnfitMail, name, fault)
		}
		if slices.Contains(names[:i], name) {
			return "", fmt.Errorf("%w: two of its files are named %q", errUnfitMail, name)
		}
		info, err := os.Stat(path)
		if err != nil {
			return "", fileReadRefusal(path, err)
		}
		if !info.Mode().IsRegular() {
			return "", fmt.Errorf("%w: %q is not a regular file", errUnfitMail, path)
		}
		names[i], sizes[i] = name, info.Size()
	}
	files, err := fitFiles(text, id, names, sizes)
	if err != nil {
		return "", err
	}
	for i, path := range paths {
		data, err := readFileOf(path, files[i].size)
		if err != nil {
			return "", err
		}
		files[i].data, files[i].sum = data, sha256.Sum256(data)
	}
	return carryFiles(text, id, files), nil
}

// fitFiles returns the files of the given names and sizes, still without
// their bytes, or the refusal when they do not fit the mail id's body.
func fitFiles(text, id string, names []string, sizes []int64) ([]attachment, error) {
	files := make([]attachment, len(names))
	var total int64
	for i, size := range sizes {
		// A size past the body limit counts as one byte past it: it cannot
		// fit, and no sum of such sizes or of their base64 lengths leaves an
		// int. Their total stops at the largest number there is.
		files[i] = attachment{name: names[i], size: int(min(size, maxStoreBody+1))}
		total += min(size, math.MaxInt64-total)
	}
	// The block without any file's bytes: what the body and names take,
	// and the room each file keeps for the receiver's line.
	need := len(carryFiles(text, id, files)) + len(files)*fileRewriteRoom
	for _, f := range files {
		need += encodedLen(f.size)
	}
	if need > maxStoreBody {
		return nil, filesOverBound(text, id, files, total)
	}
	return files, nil
}

// filesOverBound refuses files that do not fit, naming the room that does:
// with this body, these names and this many files, files whose sizes add up
// to the room fit however that total is split among them. The refused files
// did not fit, so the room is below their total. When not even empty files
// fit, the refusal says that there is no room. For one file the room is exact;
// for more it may be a few bytes short of what one split of them could take.
func filesOverBound(text, id string, files []attachment, total int64) error {
	n := len(files)
	unsized := make([]attachment, n)
	for i, f := range files {
		unsized[i] = attachment{name: f.name}
	}
	// What the body, the names and each file's room for the receiver's line
	// take: the block with every size and every base64 line left out.
	fixed := len(carryFiles(text, id, unsized)) - n*len("0") + n*fileRewriteRoom
	fits := func(room int) bool {
		return fixed+n*len(strconv.Itoa(room))+mostEncodedLen(room, n) <= maxStoreBody
	}
	if fixed+n*len("0") > maxStoreBody {
		return fmt.Errorf("%w: its files come to %d bytes and, with this body and %s, a relay mail has no room for files (files travel in base64 inside the %d-byte body limit)",
			errUnfitMail, total, fileCount(n), maxStoreBody)
	}
	// fits only turns false as the room grows: the largest room it holds for,
	// or 0 when only empty files fit.
	fit, hi := 0, maxStoreBody
	for fit < hi {
		mid := (fit + hi + 1) / 2
		if fits(mid) {
			fit = mid
		} else {
			hi = mid - 1
		}
	}
	return fmt.Errorf("%w: its files come to %d bytes and, with this body and %s, a relay mail has room for about %d bytes of files (files travel in base64 inside the %d-byte body limit); larger files are not carried yet",
		errUnfitMail, total, fileCount(n), fit, maxStoreBody)
}

// mostEncodedLen is at least the length in a files block of n files whose
// sizes add up to total, however total is split among them, and exactly
// encodedLen(total) for one file. A file of s bytes takes 4q base64
// characters, q being s/3 rounded up, and q/19 newlines rounded up, since
// a full line of 76 characters is 19 groups of 4. A split adds at most 2/3
// of a group and 18/19 of a newline per file.
func mostEncodedLen(total, n int) int {
	groups := (total + 2*n) / 3
	return 4*groups + (groups+18*n)/19
}

// readFileOf reads the regular file at path, which must still be size bytes.
func readFileOf(path string, size int) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, fileReadRefusal(path, err)
	}
	defer f.Close() //nolint:errcheck // Read-only file.
	info, err := f.Stat()
	if err != nil {
		return nil, fileReadRefusal(path, err)
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("%w: %q is not a regular file", errUnfitMail, path)
	}
	data, err := io.ReadAll(io.LimitReader(f, int64(size)+1))
	if err != nil {
		return nil, fileReadRefusal(path, err)
	}
	if len(data) != size {
		return nil, fmt.Errorf("%w: the file %q changed while it was read", errUnfitMail, path)
	}
	return data, nil
}

// fileReadRefusal names the file and the reason, without repeating the path
// an os error carries.
func fileReadRefusal(path string, err error) error {
	var pathErr *fs.PathError
	if errors.As(err, &pathErr) {
		err = pathErr.Err
	}
	return fmt.Errorf("%w: cannot read the file %q: %w", errUnfitMail, path, err)
}

// splitFiles finds the files block a body ends with for the mail id. It
// returns the text before the block, the block, and whether the body ends
// with this mail's block at all.
func splitFiles(body, id string) (text, block string, found bool) {
	end := "\n" + filesEnd + id + markerTail + "\n"
	if !strings.HasSuffix(body, end) {
		return body, "", false
	}
	i := strings.LastIndex(body, "\n"+filesBegin+id+markerTail+"\n")
	if i < 0 {
		return body, "", true
	}
	return body[:i], body[i+1:], true
}

// parseFiles reads a files block for the mail id. It checks each file's
// size and sha256 against its bytes, and refuses all of them if any check
// fails.
func parseFiles(block, id string) ([]attachment, *filesRefusal) {
	malformed := &filesRefusal{code: "malformed", sentence: "its files block is malformed"}
	lines := strings.Split(block, "\n")
	if len(lines) < 4 || lines[len(lines)-1] != "" {
		return nil, malformed
	}
	lines = lines[:len(lines)-1]
	if lines[0] != filesBegin+id+markerTail || lines[len(lines)-1] != filesEnd+id+markerTail || strings.HasPrefix(lines[1], fileLine) {
		return nil, malformed
	}
	var files []attachment
	for rest := lines[2 : len(lines)-1]; len(rest) > 0; {
		f, declared, ok := parseFileLine(rest[0])
		if !ok {
			return nil, malformed
		}
		if len(files) == maxFiles {
			return nil, &filesRefusal{code: "too-many", sentence: fmt.Sprintf("it carries more than %d files", maxFiles)}
		}
		n := 1
		for n < len(rest) && !strings.HasPrefix(rest[n], fileLine) {
			n++
		}
		data, err := base64.StdEncoding.Strict().DecodeString(strings.Join(rest[1:n], ""))
		rest = rest[n:]
		if err != nil {
			return nil, malformed
		}
		f.data = data
		if len(data) != f.size {
			return nil, &filesRefusal{code: "size-mismatch", sentence: fmt.Sprintf("%q is not the size it states", savedName(f.name)), file: &f, declaredSum: declared}
		}
		if sha256.Sum256(data) != f.sum {
			return nil, &filesRefusal{code: "sha256-mismatch", sentence: fmt.Sprintf("%q did not match its sha256", savedName(f.name)), file: &f, declaredSum: declared}
		}
		files = append(files, f)
	}
	if len(files) == 0 {
		return nil, malformed
	}
	return files, nil
}

// parseFileLine reads "file <size> <sha256> <name>".
func parseFileLine(line string) (attachment, string, bool) {
	fields := strings.SplitN(strings.TrimPrefix(line, fileLine), " ", 3)
	if !strings.HasPrefix(line, fileLine) || len(fields) != 3 {
		return attachment{}, "", false
	}
	size, err := strconv.Atoi(fields[0])
	if err != nil || size < 0 || strconv.Itoa(size) != fields[0] {
		return attachment{}, "", false
	}
	sum, err := hex.DecodeString(fields[1])
	if err != nil || len(sum) != sha256.Size || strings.ToLower(fields[1]) != fields[1] {
		return attachment{}, "", false
	}
	f := attachment{name: fields[2], size: size}
	copy(f.sum[:], sum)
	return f, fields[1], true
}

// savedName is the name a received file is saved under: the last element of
// its sent name, or unnamedFile when that is unfit. Each file has a folder
// of its own, so no two names in one mail meet.
func savedName(name string) string {
	if i := strings.LastIndexAny(name, `/\`); i >= 0 {
		name = name[i+1:]
	}
	if nameFault(name) != "" {
		return unnamedFile
	}
	return name
}

// mailFolder is the folder name of a mail's files: its id when that is a
// word of upper case letters and digits, as the sending agent's ids are, or
// a digest of the id. A plain name is in one case because a volume that
// folds case, as macOS's does by default, would put two ids that differ
// only in case in one folder. A digest is "id-" and lower case hex, so it
// meets neither a plain name nor another digest under case folding.
func mailFolder(id string) string {
	plain := id != "" && len(id) <= 64
	for i := 0; plain && i < len(id); i++ {
		c := id[i]
		plain = c >= 'A' && c <= 'Z' || c >= '0' && c <= '9'
	}
	if plain {
		return id
	}
	sum := sha256.Sum256([]byte(id))
	return "id-" + hex.EncodeToString(sum[:16])
}

// saveFiles writes a mail's files under root/<sender city>/<mail folder>,
// each as <n>/<name>, and returns their paths; a file whose name the volume
// refuses is saved as <n>/unnamedFile. The folder is written whole under a
// temporary name and then renamed into place, so it holds every file or does
// not exist. A folder already there from an earlier try of the same mail is
// used again if it holds the same files; other content refuses the files, and
// paths then names where they would be. fresh reports whether this call wrote
// them, also when it then failed to make them durable.
func saveFiles(root, senderCity, id string, files []attachment) (paths []string, fresh bool, refusal *filesRefusal, err error) {
	cityDir := filepath.Join(root, senderCity)
	for _, dir := range []string{root, cityDir} {
		if err := makeFolder(dir); err != nil {
			return nil, false, nil, localError("making the files folder", err)
		}
	}
	mailDir := filepath.Join(cityDir, mailFolder(id))
	names := make([]string, len(files))
	for i, f := range files {
		names[i] = savedName(f.name)
	}
	pathsOf := func() []string {
		paths := make([]string, len(names))
		for i, name := range names {
			paths[i] = filepath.Join(mailDir, strconv.Itoa(i+1), name)
		}
		return paths
	}
	info, err := os.Lstat(mailDir)
	switch {
	case err == nil:
		if info.IsDir() {
			settleNames(mailDir, names)
			same, err := sameFiles(mailDir, names, files)
			if err != nil {
				return nil, false, nil, err
			}
			if same {
				if err := syncFolders(root, cityDir); err != nil {
					return nil, false, nil, err
				}
				return pathsOf(), false, nil, nil
			}
		}
		return pathsOf(), false, &filesRefusal{code: "conflict", sentence: "files were saved earlier under this mail's id with other content"}, nil
	case !errors.Is(err, fs.ErrNotExist):
		return nil, false, nil, localError("reading the files folder", err)
	}
	if err := removePartials(cityDir); err != nil {
		return nil, false, nil, err
	}
	tmp, err := os.MkdirTemp(cityDir, partialPrefix)
	if err != nil {
		return nil, false, nil, localError("making the files folder", err)
	}
	defer func() {
		if err != nil {
			_ = os.RemoveAll(tmp)
		}
	}()
	for i, f := range files {
		if names[i], err = writeReceived(filepath.Join(tmp, strconv.Itoa(i+1)), names[i], f.data); err != nil {
			return nil, false, nil, err
		}
	}
	if err = syncDir(tmp); err != nil {
		return nil, false, nil, localError("saving received files", err)
	}
	if err = os.Rename(tmp, mailDir); err != nil {
		return nil, false, nil, localError("saving received files", err)
	}
	if err = syncFolders(root, cityDir); err != nil {
		return pathsOf(), true, nil, err
	}
	return pathsOf(), true, nil, nil
}

// makeFolder makes dir unless it is a folder already. A link to a folder is
// none: what lies behind it is not the agent's to write or remove.
func makeFolder(dir string) error {
	err := os.Mkdir(dir, privateDirMode)
	if !errors.Is(err, fs.ErrExist) {
		return err
	}
	info, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return syscall.ENOTDIR
	}
	return nil
}

// syncFolders makes a mail's folder in cityDir durable by name, with the
// folders above it, which this save may have made too. A try that finds the
// folder there syncs again: the try that wrote it may have failed to.
func syncFolders(root, cityDir string) error {
	for _, dir := range []string{cityDir, root, filepath.Dir(root)} {
		if err := syncDir(dir); err != nil {
			return localError("saving received files", err)
		}
	}
	return nil
}

// openFile creates a received file. Tests replace it to stand in for a
// volume that refuses a name.
var openFile = os.OpenFile

// nameRefused reports whether creating a file may have failed for its name's
// sake: a volume answers EILSEQ (macOS's, for a code point it does not know),
// EINVAL or ENAMETOOLONG for a name it cannot hold. ENAMETOOLONG also says
// that the whole path is too long, which is the state folder's fault:
// unnamedFile, tried next, meets that one too.
func nameRefused(err error) bool {
	return errors.Is(err, syscall.EILSEQ) || errors.Is(err, syscall.EINVAL) || errors.Is(err, syscall.ENAMETOOLONG)
}

// writeReceived creates the numbered folder sub and a new file in it, and
// never opens an existing file. It returns the name it saved the file under:
// name, or unnamedFile when the volume refuses name. Any other failure, or
// one that unnamedFile meets too, is the disk's and is returned.
func writeReceived(sub, name string, data []byte) (saved string, err error) {
	if err := os.Mkdir(sub, privateDirMode); err != nil {
		return "", localError("saving a received file", err)
	}
	const flags = os.O_WRONLY | os.O_CREATE | os.O_EXCL | noFollow
	f, err := openFile(filepath.Join(sub, name), flags, privateFileMode)
	if nameRefused(err) {
		name = unnamedFile
		f, err = openFile(filepath.Join(sub, name), flags, privateFileMode)
	}
	if err != nil {
		return "", localError("saving a received file", err)
	}
	defer func() {
		if cerr := f.Close(); cerr != nil && err == nil {
			err = localError("saving a received file", cerr)
		}
	}()
	if _, err := f.Write(data); err != nil {
		return "", localError("saving a received file", err)
	}
	if err := f.Sync(); err != nil {
		return "", localError("saving a received file", err)
	}
	if err := syncDir(sub); err != nil {
		return "", localError("saving a received file", err)
	}
	return name, nil
}

// settleNames gives each file in names the name it was saved under in mailDir:
// unnamedFile, as for a name the volume refused, when its numbered folder holds
// that and not the name it has in names.
func settleNames(mailDir string, names []string) {
	for i, name := range names {
		sub := filepath.Join(mailDir, strconv.Itoa(i+1))
		if _, err := os.Lstat(filepath.Join(sub, name)); err == nil {
			continue
		}
		if _, err := os.Lstat(filepath.Join(sub, unnamedFile)); err == nil {
			names[i] = unnamedFile
		}
	}
}

// sameFiles reports whether mailDir holds exactly the files and nothing
// else: the numbered folders 1 to n, each holding only its file under its
// saved name in names, a regular file with the same size and sha256. An error
// means mailDir could not be read, which says nothing of its content: the mail
// is tried again, and only content that really differs refuses its files.
func sameFiles(mailDir string, names []string, files []attachment) (bool, error) {
	entries, err := os.ReadDir(mailDir)
	if err != nil {
		return false, localError("reading the files folder", err)
	}
	if len(entries) != len(files) {
		return false, nil
	}
	// A folder's entries have distinct names, so n distinct numbers from 1
	// to n are each of them once.
	for _, e := range entries {
		n, err := strconv.Atoi(e.Name())
		if err != nil || n < 1 || n > len(files) || strconv.Itoa(n) != e.Name() || !e.IsDir() {
			return false, nil
		}
		sub := filepath.Join(mailDir, e.Name())
		inner, err := os.ReadDir(sub)
		if err != nil {
			return false, localError("reading a saved file's folder", err)
		}
		if len(inner) != 1 || !inner[0].Type().IsRegular() {
			return false, nil
		}
		if inner[0].Name() != names[n-1] {
			return false, nil
		}
		path := filepath.Join(sub, names[n-1])
		info, err := os.Lstat(path)
		if err != nil {
			return false, localError("reading a saved file", err)
		}
		if !info.Mode().IsRegular() || info.Size() != int64(files[n-1].size) {
			return false, nil
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return false, localError("reading a saved file", err)
		}
		if sha256.Sum256(data) != files[n-1].sum {
			return false, nil
		}
	}
	return true, nil
}

// removePartials removes the unfinished folders a stopped save left in
// cityDir: the entries of that one folder, read as it is named, whose names
// start with partialPrefix, and nothing else. The path is never a pattern,
// so a state folder named with a glob character reaches no other path.
// Saves are one at a time, so none of them is being written.
func removePartials(cityDir string) error {
	entries, err := os.ReadDir(cityDir)
	if err != nil {
		return localError("reading the files folder", err)
	}
	for _, e := range entries {
		if !strings.HasPrefix(e.Name(), partialPrefix) {
			continue
		}
		if err := os.RemoveAll(filepath.Join(cityDir, e.Name())); err != nil {
			return localError("removing an unfinished files folder", err)
		}
	}
	return nil
}

// localError is an error of the agent's own files folder with the local
// path an os error carries left out, so no path of the state folder reaches
// a log line, /healthz or its header. What failed stays in doing, and the
// cause stays wrapped.
func localError(doing string, err error) error {
	var pathErr *fs.PathError
	var linkErr *os.LinkError
	switch {
	case errors.As(err, &pathErr):
		err = pathErr.Err
	case errors.As(err, &linkErr):
		err = linkErr.Err
	}
	return fmt.Errorf("%s: %w", doing, err)
}

// sentName is the name f was sent under when the file at path was saved under
// another because the volume refused it, and empty otherwise.
func sentName(path string, f attachment) string {
	if name := savedName(f.name); name != filepath.Base(path) {
		return name
	}
	return ""
}

// deliveredBody is the text followed by a list of the saved files. A file
// whose name the volume refused has a second line with the name it was sent
// under. Senders keep no room for those lines, so a body they would take past
// the store's limit is filed without them; the log has the names.
func deliveredBody(text string, paths []string, files []attachment) string {
	body := savedList(text, paths, files, true)
	if len(body) > maxStoreBody {
		return savedList(text, paths, files, false)
	}
	return body
}

// savedList writes deliveredBody, with or without the lines of sent names.
func savedList(text string, paths []string, files []attachment, withSent bool) string {
	var b strings.Builder
	b.WriteString(paragraphBreak(text))
	fmt.Fprintf(&b, "Files (%d), saved by the mail relay agent:\n", len(files))
	for i, f := range files {
		fmt.Fprintf(&b, "- %s (%d bytes, sha256 %x)\n", paths[i], len(f.data), f.sum)
		if sent := sentName(paths[i], f); sent != "" && withSent {
			fmt.Fprintf(&b, "  sent as %q\n", sent)
		}
	}
	return b.String()
}

// refusedBody is the text before the files block followed by the one
// sentence of the refusal, which quotes a file only by its saved name. When
// the sentence would take a body that fits the store's limit past it, the
// body is filed as it came, block and all, as an agent that does not take
// files files it: the mail's own text is never cut, and the refusal is in
// the log.
func refusedBody(body, text string, r *filesRefusal) string {
	refused := paragraphBreak(text) + "The mail relay agent refused this mail's files: " + r.sentence + "; no file was saved.\n"
	if len(refused) > max(maxStoreBody, len(body)) {
		return body
	}
	return refused
}

// paragraphBreak ends non-empty text with a blank line.
func paragraphBreak(text string) string {
	switch {
	case text == "":
		return ""
	case strings.HasSuffix(text, "\n"):
		return text + "\n"
	}
	return text + "\n\n"
}

// mailForm is one body a received mail can be filed with.
type mailForm struct {
	body  string
	names bool // the body names the files saved in the mail's folder
}

// unpacked is a received mail ready to be filed.
type unpacked struct {
	mail envelope.Mail // as it came
	form mailForm      // what to file
	// earlier holds the other forms an earlier try of this mail may have been
	// filed in, before its answer was lost.
	earlier []mailForm
	refusal *filesRefusal // why the form names no files, when they were refused
}

// errFolderTaken marks a set-aside mail whose folder holds the files of
// another mail under the same id that has not ended. Which of the two the city
// will hold is still open, so the set-aside mail waits for its next try.
var errFolderTaken = errors.New("another mail under this id has saved files and is not settled")

// unpack saves the files a received mail carries and returns the mail to
// file: its body names each saved file's path, size and sha256 in place of
// the files block, or says in one sentence why none was saved. A mail
// without a block is filed as it came. late is set for a set-aside mail,
// whose files are not refused for a folder that another unsettled mail wrote.
// The caller holds the turn of the mail's folder. An error means the files
// could not be written; the mail is tried again.
func (r *receiver) unpack(dl relay.Delivery, label envelope.Label, m envelope.Mail, late bool) (unpacked, error) {
	text, block, found := splitFiles(m.Body, label.ID)
	// An agent that knows no files block files the body as it came.
	asSent := mailForm{body: m.Body}
	if !found {
		return unpacked{mail: m, form: asSent}, nil
	}
	if len(m.Body) > maxStoreBody {
		// The bound the sending agent keeps. A mail without a block has none
		// but the envelope's and the store's.
		over := &filesRefusal{code: "over-bound", sentence: fmt.Sprintf("with them the mail is over the %d bytes a mail with files may have", maxStoreBody)}
		return refusedMail(m, text, over, asSent), nil
	}
	files, refusal := parseFiles(block, label.ID)
	if refusal != nil {
		return refusedMail(m, text, refusal, asSent), nil
	}
	root, err := filepath.Abs(filepath.Join(r.s.StateDir, filesDir))
	if err != nil {
		return unpacked{}, localError("finding the files folder", err)
	}
	key, digest := filingKey(label.From, label.ID), sha256.Sum256(dl.Envelope)
	r.filesMu.Lock()
	paths, fresh, refusal, err := saveFiles(root, label.From, label.ID, files)
	r.filesMu.Unlock()
	if fresh {
		folder := savedFolder{path: filepath.Join(root, label.From, mailFolder(label.ID)), mail: digest}
		for i, f := range files {
			folder.names = append(folder.names, filepath.Base(paths[i]))
			folder.files = append(folder.files, attachment{name: f.name, size: f.size, sum: f.sum})
			line := fmt.Sprintf("saved number=%d id=%q from=%s file=%q size=%d sha256=%x", dl.Number, label.ID, label.From, filepath.Base(paths[i]), len(f.data), f.sum)
			if sent := sentName(paths[i], f); sent != "" {
				line += fmt.Sprintf(" sent=%q", sent)
			}
			r.log.printf("%s", line)
		}
		r.folders.wrote(key, folder)
	}
	if err != nil {
		return unpacked{}, err
	}
	if refusal != nil {
		if late && r.folders.ofAnother(key, digest) {
			return unpacked{}, errFolderTaken
		}
		// If this mail wrote the folder, which holds something else now, an
		// earlier try may have filed the mail with the names it saved.
		if own, ok := r.folders.of(key, digest); ok {
			paths = own.paths()
		}
		return refusedMail(m, text, refusal, asSent, mailForm{body: deliveredBody(text, paths, files), names: true}), nil
	}
	delivered := mailForm{body: deliveredBody(text, paths, files), names: true}
	return unpacked{mail: m, form: delivered, earlier: []mailForm{asSent}}, nil
}

// refusedMail is a mail filed without its files.
func refusedMail(m envelope.Mail, text string, refusal *filesRefusal, earlier ...mailForm) unpacked {
	return unpacked{mail: m, form: mailForm{body: refusedBody(m.Body, text, refusal)}, earlier: earlier, refusal: refusal}
}

// reportRefusal says in the log and in /healthz that a mail's files were
// refused.
func (r *receiver) reportRefusal(dl relay.Delivery, label envelope.Label, refusal *filesRefusal) {
	line := fmt.Sprintf("files-refused number=%d id=%q from=%s reason=%s", dl.Number, label.ID, label.From, refusal.code)
	if f := refusal.file; f != nil {
		line += fmt.Sprintf(" file=%q size=%d sha256=%s", savedName(f.name), f.size, refusal.declaredSum)
	}
	r.log.printf("%s", line)
	r.status.fault(Fault{At: r.d.Now(), Kind: "files-refused", Number: dl.Number, From: label.From, ID: label.ID, Detail: refusal.code})
}
