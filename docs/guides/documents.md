# Document Management

## Current status

**Implemented foundation; advanced processing is partial.** Odyssey ERP offers the
document control, managed storage, versioning, approval, signature and access in
`internal/documents/`. The text of files is read and searched
([below](#the-text-of-documents)). Collaboration has durable worker/repository paths, but a
realtime transport still needs a provider.

## Supported scope

- **Documents & Versions:** Hierarchical storage with category organization and version control.
- **Classifications & Security:** Document classification levels (Public, Internal, Confidential, Restricted) backed by granular Access Control Lists (ACLs) defining Read, Write, Admin, Approve, and Sign permissions.
- **Numbering Rules:** Auto-generation of document numbers based on configurable patterns (prefixes, suffixes, and sequences).
- **Review Workflows:** Multi-step review and approval workflows with role or user assignments.
- **E-Signatures:** Secure electronic signatures with cryptographic challenges, hashing, and meaning tracking (compliant with standard e-signature regulations).
- **Retention, legal holds and disposal:** see [How long documents are kept](#how-long-documents-are-kept).
- **Audit Trails:** Comprehensive logging of document access events (views, downloads, shares, prints).
- **Cross-Module Linking:** Capabilities to link documents as references or attachments to records in other modules (e.g., Sales, Procurement).
- **Text and Search:** see [The text of documents](#the-text-of-documents).
- **Collaboration Persistence:** Sessions use cryptographically random tokens and
  immutable, company-scoped change records. A websocket/realtime delivery layer is
  intentionally outside the document service.

## The life of a document

1. **Create** (`documents.upload`): title, category, classification. The number follows
   the numbering rule of the category or company; a company without a classification or
   rule gets `INTERNAL` and `DOC-<year>-<5 digits>`.
2. **Upload** a version (`documents.version`). The classification limits file types and
   size.
3. **Submit for review**, and somebody with `documents.review` or `documents.approve`
   approves or rejects it. The author of a version does not approve it. Who approved it
   and when is kept with the version.
4. **Sign** (`documents.sign`): the page opens a one-time challenge that lasts five
   minutes, and the signer enters their password or a code of the second step.
5. **Publish** (`documents.approve`): an approved version comes into force and the one
   before it is superseded. A classification that does not ask for approval lets a draft
   be published; one that asks for a signature needs one first.
6. **Archive** and bring back (`documents.admin`). Nothing is added to an archived
   document.

## How long documents are kept

`/documents/control/retention` (`documents.admin`; not under `v0.10-core`) has the policies, the
legal holds, and what waits for a decision. Without a policy everything is kept without an end.

- A **policy** covers the documents of a category, of a classification, of both together, or all of
  the company. It counts days from the upload, the approval or the publication of a version, or from
  the day on which it was replaced or its document archived. If several cover a version, the one that
  names more wins; of policies on categories only the nearest counts, and then the one that keeps
  the version longest. One whose event has not happened yet keeps it without an end. A category covers all below it. The page
  of the versions shows until when each is kept, and which policy still waits for its event.
- Every night (`documents:disposition`, 18:00 UTC, which is 01:00 in Jakarta) the worker proposes to dispose of versions whose
  time is over. It never proposes a version that is in force, under review, or approved and waiting to
  be published; archive the document first. The worker acts as `WORKER_SYSTEM_USER_ID`.
- Somebody **decides**: dispose of it, or keep it until a day, with a reason. Several can be chosen;
  the decision counts for all of them or for none. The list says what else uses the document, such
  as an expense claim. A person can propose a version as well, on the page of its versions, and then
  somebody else decides. If the version is still to be kept, they have to say that it goes earlier,
  and whoever decides sees until when. An approval can be taken back until the night. If a policy that is added after it
  keeps the version, it has to be decided again.
- The next night an approved version loses its file and the text that was read from it. Its row
  stays with the size and checksum of the file, who decided, and why, and there is a row in the audit
  trail. A file that several versions share goes with the last of them. If the storage fails, the
  worker tries again the next night, and the page says so. It also says if there was no file, which can
  mean that the worker looks at another storage than the server.
- A **legal hold** covers one document, a category, a classification or the whole company, also what
  is added to it later. Nothing under it is proposed, approved or disposed of, not even what was
  approved before: that has to be decided again. A hold on a category covers all below it. Releasing it
  needs a reason and disposes of nothing by itself.
- Stopping a policy withdraws what it proposed and nobody has decided. Its versions fall to the next
  policy that covers them.

Backups keep files that were disposed of for as long as they are kept themselves.

## The text of documents

Served by the profile `full`. When a version is uploaded, on the page or through the portal, the
worker reads the text of its file. Nobody has to ask for it.

- A **PDF** that has a text gives it as it is. Pages without one, such as scans, are recognised by
  [Tesseract](https://github.com/tesseract-ocr/tesseract) in Indonesian and English, and so are
  **pictures** (PNG, JPEG, TIFF, GIF, BMP, WebP). Files that are text already are taken over. Other
  types, such as Word and Excel, are not read. What a file is, is seen from its content.
- The page of the versions says how far it is: waiting, being read, read, or why not: no program
  installed, a password, a damaged file, too large, too slow. Pages that were not read are counted: those
  beyond the limits below, those that broke, and those after the 2,000th. Where it can help there is a button
  to try again, also when only some pages are left out; until then the page shows what was read before. Versions from before this release have a button **Read the text** (`documents.version` and the
  right to write in the document); they are not read by themselves. The page does not reload by itself.
- **Show the text** needs the right to read the document, and is recorded as an access (`PREVIEW`), like a
  download. A text that was recognised can have mistakes, and the page says so: what counts is the file.
- The **search of the library** (`/documents/library`, `/documents/search`) looks at the texts as well as
  at number, title and description, and shows version, page and the words around what it found. Other
  forms of a word are found in both languages (*setuju* finds *menyetujui*). All words have to be on the
  same page; `"words in quotes"` have to follow each other, and `-word` leaves out. A search has at most
  20 words and 200 letters; a longer one is not carried out, and one that takes the database more than five
  seconds is given up. The page says so. It shows documents
  that the user may read, and no others, by the same rule as the pages; portal accounts do not reach it.
  The words around a find are not recorded as an access.
- The text goes when the version is disposed of, and stays under a legal hold, as the file does. It is in
  the table `doc_search_indices` and in its backups, and in no log, audit entry or notice.

**What it needs.** The image of this repository has the programs (`poppler-utils`, `tesseract-ocr` and
its data for `eng` and `ind`). On a server of your own install them for the worker: on Debian and Ubuntu
`poppler-utils tesseract-ocr tesseract-ocr-ind`, and start the worker again. Without them it says at its
start what is missing, texts of their own are still read as far as they can be, and the page says that recognition is
not installed. Only Linux is supported.

| Variable | Default | |
| --- | --- | --- |
| `DOCUMENT_TEXT` | `true` | `false` reads nothing. Set it for the web process and the worker alike |
| `DOCUMENT_TEXT_LANGUAGES` | `ind+eng` | Codes of Tesseract. Each needs its data |
| `DOCUMENT_TEXT_TIMEOUT` | `5m` | For a whole file with fetching it, 25 minutes at most. Pages that were read until then are kept |
| `DOCUMENT_TEXT_MAX_PAGES` | `50` | Pages that are recognised, of a PDF or a TIFF. The page says how many were left out |
| `DOCUMENT_TEXT_MAX_MB` | `50` | Larger files are not read, and neither is a file with more than 10 MB of text |
| `DOCUMENT_TEXT_MEMORY_MB` | `1024` | For each program |
| `DOCUMENT_TEXT_AT_ONCE` | `1` | Files at the same time, in each worker process |

**How it runs.** Files wait in a queue of their own (`document-text`), so emails and postings do not wait
for a scan. The programs run without a shell and without the settings of the worker in their environment,
with a limit to time, memory and what they write, in a directory for that one file which goes away with it
(under `TMPDIR`; have as much space there as the largest file). They run as the user of the worker, so keep
them up to date like the worker itself. The worker and the web application hide their environment, memory and open files from them
(they are not dumpable: they leave no core file, and only root can attach a debugger). That does not help a
process that runs as root with all its rights, and it does not hide files that its user may read, such as the
settings of a [native installation](../DEPLOYMENT.md). There, add `InaccessiblePaths=/opt/odyssey/.env` to the
unit of the worker: systemd reads that file before the worker starts. `ProtectHome=yes`, and
`ProtectSystem=strict` with `ReadWritePaths=` for the documents and board packs, close the rest. A worker that is stopped in the middle leaves the file to the
next. Every ten minutes `documents:text_sweep` takes up files that were lost, and removes the directories
of workers that were killed. A file that stops the worker five times is given up. An error that has nothing to
do with the file, such as a full disk, is tried six times and then kept in `doc_ocr_jobs.error_message`.

## Who may open and change a document

The permissions above say what somebody may do in the module. The entries on the page
**Access** of a document, and those of its classification, narrow it down. The rule is
the function `document_may` of migration `000168`, used by the pages, the lists and the
search alike:

- Without entries, the permission of the module is enough.
- Once an access is given to somebody in particular, only those who are named and the
  owner have it. `WRITE`, `APPROVE` and `SIGN` include `READ`, and `ADMIN` includes all.
- An entry that allows gives nothing once it has ended, but the document stays restricted
  until the entry is removed. Otherwise it would open to everybody on that day.
- A refusal wins while it lasts, also against the owner. To refuse `ADMIN` refuses
  everything.
- Somebody has one entry for each access; another effect or time replaces it. The only
  entry that restricts a document cannot be turned into a refusal, which would open the
  document to all others.
- On `v0.11-finance` a role that is allowed counts for whoever holds it in the whole
  company, one that is refused also for whoever holds it in a single branch.
- Entries for a role count for whoever holds it, on `v0.11-finance` in that company.
- `documents.admin` is not bound by entries, or a mistake could not be corrected.
- Somebody who may not read a document is not told that it exists.

## Differences of the profile `v0.10-core`

Its certification describes the module without these controls, so there they are off:
access entries are stored but not enforced, an author can approve their own version, a
signature needs no password, and nothing is published, archived or removed from the
access page. Retention is started for each version by hand and counts from that day. The addresses under `/documents/control` do not exist there.

## Notices

Those who may review a document hear within minutes that one waits, and every morning as long as it does; its author hears that
it was approved or refused. Access entries count: whoever may not read a document hears nothing of it. See
[Notifications](notifications.md).

## Gaps

Text is not read from Word, Excel and other office files. Realtime collaborative
editing and websocket fan-out are not included in the persistence layer.
