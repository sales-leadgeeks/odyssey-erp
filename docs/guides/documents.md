# Document Management

## Current status

**Implemented foundation; advanced processing is partial.** Odyssey ERP offers the
document control, managed storage, versioning, approval, signature and access in
`internal/documents/`. Retention is applied to versions; the pages for policies, legal
holds and disposal are missing. OCR and collaboration now have
durable worker/repository paths, but binary OCR and a realtime transport still need
deployment-specific providers.

## Supported scope

- **Documents & Versions:** Hierarchical storage with category organization and version control.
- **Classifications & Security:** Document classification levels (Public, Internal, Confidential, Restricted) backed by granular Access Control Lists (ACLs) defining Read, Write, Admin, Approve, and Sign permissions.
- **Numbering Rules:** Auto-generation of document numbers based on configurable patterns (prefixes, suffixes, and sequences).
- **Review Workflows:** Multi-step review and approval workflows with role or user assignments.
- **E-Signatures:** Secure electronic signatures with cryptographic challenges, hashing, and meaning tracking (compliant with standard e-signature regulations).
- **Retention & Legal Holds:** Automated retention policies with disposition actions (Archive, Delete) and explicit Legal Holds that prevent document destruction.
- **Audit Trails:** Comprehensive logging of document access events (views, downloads, shares, prints).
- **Cross-Module Linking:** Capabilities to link documents as references or attachments to records in other modules (e.g., Sales, Procurement).
- **OCR and Search:** OCR jobs are persisted and dispatched through Asynq. Text-based
  blobs are extracted by the built-in worker and indexed across title, keywords, and
  content with tenant-scoped PostgreSQL full-text search. A configured OCR extractor
  is required for scanned PDFs and images.
- **Collaboration Persistence:** Sessions use cryptographically random tokens and
  immutable, company-scoped change records. A websocket/realtime delivery layer is
  intentionally outside the document service.
- **Retention Worker:** Expired schedules become pending disposition requests. The
  scheduled disposition worker checks version-specific legal holds before deleting
  managed storage and archiving the version; approval remains explicit.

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
access page. The addresses under `/documents/control` do not exist there.

## Gaps

Scanned-PDF/image OCR still requires an injected OCR provider; the default extractor
rejects binary input rather than returning fabricated text. Realtime collaborative
editing and websocket fan-out are not included in the persistence layer. The current
disposition executor archives versions and removes their managed blob; richer policy
actions and blob-reference garbage collection remain follow-up work.
