# Notices by WhatsApp

People who work here can have the [notices](notifications.md) that they choose on their phone, besides the bell and email.
Nothing is sent until the company has switched it on, and somebody has confirmed their number and chosen a kind. This is part of
the release profile `full`; the others have no address to which a provider sends its news. Customers get no messages, and there is
no way to send SMS.

**Nobody has tried this against a real account yet.** It speaks version `v25.0` of the Cloud API of Meta. See
[What this is based on](#what-this-is-based-on) and [Before the first real message](#before-the-first-real-message).

## Setting up

1. At Meta, have a WhatsApp Business account with a number and a payment method, an app, and a system user with a token that may
   use `whatsapp_business_messaging` and `whatsapp_business_management`.
2. Under `/settings/integrations`, connect WhatsApp with `access_token`, `phone_number_id`, `business_account_id` and
   `app_secret`, and enable the connection.
3. Its page shows the notification address and a *Verify token*. Enter both at Meta as the webhook of the app, and subscribe to
   the fields `messages` and `message_template_status_update`. Meta checks the address at once by GET, and the page says when.
   The token follows from `app_secret`: with another secret there is another token.
4. Have templates approved at Meta (below), and press *Fetch the list of templates*.
5. Choose one for the code and one for the notices, others for certain kinds if you like, and switch it on. It cannot be
   switched on before the address was checked: nobody would know which messages have failed, or who has written STOP.

## Templates

Meta sends only texts that it has approved to people who have not written first. The page lists all of them with their state, and
says of each that cannot be used why.

| For | Category | Placeholders |
|---|---|---|
| The code with which somebody confirms their number | Authentication | exactly one; the button that copies it is filled in as well |
| Notices | Utility | `{{1}}` title, `{{2}}` what it is about, `{{3}}` link; or by name `{{title}}`, `{{text}}`, `{{link}}`. The title is required |

A button may lead to `https://<this program>/{{1}}` and then opens the page of the notice. Headers with a placeholder, a picture
or a file are not used. A template with the language `id` gets the Indonesian side of a notice, any other the English one. For
example:

```text
Kabar dari Odyssey: *{{1}}*. {{2}}. Balas STOP bila tidak ingin menerima pesan ini lagi.
News from Odyssey: *{{1}}*. {{2}}. Reply STOP if you do not want these messages any more.
```

**On a locked phone** the title and the short text of a notice can be read by whoever holds it, unless its owner has set the
phone otherwise. That is why notices about cash and payments, personnel, passwords and emergency access come by email until the
company chooses a template for the kind itself. A template with `{{1}}` alone says no more than the title.

The list is fetched again every hour, and news of Meta about a template counts at once. If one that was chosen is stopped, the
page says so and its notices go by email.

## People

On `/settings/notices` everybody whose company sends by WhatsApp enters their number, agrees, and gets a code of six digits that
is valid for ten minutes and five attempts. Three codes an hour and six a day go to a person, and to a number, whoever asks for
them and in whichever company. After that they choose WhatsApp for each kind. Another number takes the place of the first when it
is confirmed, not before. Whoever has no confirmed number gets each kind as they have chosen it for the app and email. Kinds
about their own security come in the app and by email in any case, and news about connections that do not work never by WhatsApp.

Whoever writes `STOP`, `BERHENTI` or `UNSUBSCRIBE` gets nothing at that number any more, from any company, and no code either, also
if they work nowhere here and a colleague has only mistyped a number. It is kept by a hash of the number. A number that was
confirmed before a STOP does not count any more, for anybody: whoever wants messages again confirms it with a new code. Whoever had
confirmed it asks for the code on the same page. Anybody else first writes `START` or `MULAI` from that phone to the number that
got the STOP: that allows codes again, and nothing more.
`number_consents` keeps when somebody has agreed or stopped, and how.

## What becomes of a message

- **Once.** A notice is a row in `phone_messages` and a command in the outbox, by its key. The Cloud API does not recognise a
  message that it has had before. So one that got no answer, or during which the worker has stopped, is not sent again; if Meta
  does not say within half an hour that it has it, it goes by email.
- **Asked again before it goes.** A message can wait for an hour. Right before it goes the worker looks whether the number is still
  that of the person, nobody has written STOP, they still work in the company with an open account, and the company still sends.
- **By email instead.** What Meta refuses and what fails later goes by email, once; not if the person gets that kind by email
  anyway. What cannot be sent at all (no connection, one that does not work, no usable template, the limit of the month, STOP), or
  is not to go any more, goes by email only if the person would get it nowhere else. Whoever does not work in the company any more
  gets no email either, and the page does not say that one went. Limits of
  Meta and failures of its servers are tried again for half an hour, and nothing waits for more than an hour.
- **A message that Meta has taken and that is not delivered,** because a phone is off, does not go by email: it can still
  arrive, and nobody is to get the same twice. Meta says so if it gives up.
- **A notice of a company goes only through the connection of that company.** If it is not known which company it is about, as with
  a new password, only somebody who works in a single one gets it by WhatsApp.
- **The morning.** What is due comes as one message from each company, with the kinds that somebody has chosen for WhatsApp. What
  cannot go there is in the one email of the morning. If the message fails after that, a second email has what was in it.

The page of the connection shows the last fifty messages: sent, delivered, read or failed, with the reason and what to do about
it, how many went out this month, and how many Meta bills. It says no amounts, because Meta sends none. *Limit of messages in a
month* is 1,000 until somebody enters another number; codes count, and messages of which nobody knows whether they went.

## Personal data

Numbers are shown with their last three digits only, also to their owner, and are not in logs. The connection keeps neither what
people write to the number of the company nor from which number: of a notice of Meta only its states are stored. What a message
says is in its command until that has ended, and in the email that may go instead until the message has arrived, thirty days at
most. Rows of messages are removed after 400 days.

## What this is based on

The documentation of Meta (developers.facebook.com) could not be opened while this was written. Paths, fields and states are those
of published clients: `@great-detail/whatsapp` 9.2.0 and `@kapso/whatsapp-cloud-api` 0.4.0 on npm, and
`github.com/piusalfred/whatsapp` 0.1.12. Summaries of a web search of Meta's pages about
[error codes](https://developers.facebook.com/documentation/business-messaging/whatsapp/support/error-codes),
[states of messages](https://developers.facebook.com/documentation/business-messaging/whatsapp/webhooks/reference/messages/status) and
[templates for codes](https://developers.facebook.com/documentation/business-messaging/whatsapp/templates/authentication-templates/authentication-templates)
agree with them as far as they go. From general knowledge, and in none of these: that parameters may not contain line breaks, the
limit of 1,024 characters, `appsecret_proof`, and how a code is sent to the button that copies it. That Meta repeats its news for
days, and in any order, is said by third parties.

## Before the first real message

With a test number of Meta, look at each of these once, and note the day in the [feature matrix](../reference/feature-matrix.md):
the check of the address; the list of templates; a code with its button; a notice with its button; delivered and read on the
page; a number without WhatsApp; STOP; a token that was taken away.

Meta keeps a version of its API for about two years: look at `graphVersion` in `internal/connectors/providers/whatsapp/client.go`
before 2028.
