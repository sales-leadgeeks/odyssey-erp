# Document Management

## Current status

**Implemented foundation; advanced processing is partial.** Odyssey ERP offers the
document control, managed storage, versioning, approval, signature and access in
`internal/documents/`. OCR and collaboration now have
durable worker/repository paths, but binary OCR and a realtime transport still need
deployment-specific providers.

## Supported scope

- **Documents & Versions:** Hierarchical storage with category organization and version control.
- **Classifications & Security:** Document classification levels (Public, Internal, Confidential, Restricted) backed by granular Access Control Lists (ACLs) defining Read, Write, Admin, Approve, and Sign permissions.
- **Numbering Rules:** Auto-generation of document numbers based on configurable patterns (prefixes, suffixes, and sequences).
- **Review Workflows:** Multi-step review and approval workflows with role or user assignments.
- **E-Signatures:** Secure electronic signatures with cryptographic challenges, hashing, and meaning tracking (compliant with standard e-signature regulations).
- **Retention, legal holds and disposal:** see [How long documents are kept](#how-long-documents-are-kept).
- **Audit Trails:** Comprehensive logging of document access events (views, downloads, shares, prints).
- **Cross-Module Linking:** Capabilities to link documents as references or attachments to records in other modules (e.g., Sales, Procurement).
- **OCR and Search:** OCR jobs are persisted and dispatched through Asynq. Text-based
  blobs are extracted by the built-in worker and indexed across title, keywords, and
  content with tenant-scoped PostgreSQL full-text search. A configured OCR extractor
  is required for scanned PDFs and images.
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
  names more wins, and then the longer one. The page of the versions shows until when each is kept.
- Every night (`documents:disposition`, 01:00 UTC) the worker proposes to dispose of versions whose
  time is over. It never proposes a version that is in force or under review; archive the document
  first. The worker acts as `WORKER_SYSTEM_USER_ID`.
- Somebody **decides**: dispose of it, or keep it until a day, with a reason. A person can propose a
  version as well, on the page of its versions, and then somebody else decides.
- The next night an approved version loses its file and the text that was read from it. Its row
  stays with the size and checksum of the file, who decided, and why, and there is a row in the audit
  trail. A file that several versions share goes with the last of them. If the storage fails, the
  worker tries again the next night, and the page says so.
- A **legal hold** covers one document, a category, a classification or the whole company, also what
  is added to it later. Nothing under it is proposed, approved or disposed of, not even what was
  approved before. Releasing it needs a reason and disposes of nothing by itself.
- Stopping a policy withdraws what it proposed and nobody has decided. Its versions fall to the next
  policy that covers them.

Backups keep files that were disposed of for as long as they are kept themselves.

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

## Gaps

Scanned-PDF/image OCR still requires an injected OCR provider; the default extractor
rejects binary input rather than returning fabricated text. Realtime collaborative
editing and websocket fan-out are not included in the persistence layer.
