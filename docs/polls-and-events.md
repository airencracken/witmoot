# Polls and "who's coming"

Most plans start with a question: where shall we eat, which weekend works,
who is coming on Saturday. When you start a conversation, Witmoot can attach a
poll, a "who's coming" event, or both. You choose them on the **Start a
conversation** page. They cannot be added to a conversation later.

## Asking a question

Open **Add a poll** and fill in:

- **Poll question**: up to 160 characters.
- **Choices**: two to ten, one per line, up to 120 characters each. Each
  choice must be different; "Park" and "park" count as the same.
- **Allow more than one answer**: leave it unticked for a single choice, or
  tick it to let people pick any number of answers.
- **Closes (optional)**: a date and time within the next two years, in your
  display time zone. Leave it empty to keep the poll open until you close it.

Everyone who can post in the conversation can vote and change their vote until
the poll closes. The person who started the poll, or any owner, can choose
**Close poll** early. A closed poll keeps its results.

### Reading the results

Each answer shows its votes, its percentage and a bar, with the names of the
people who chose it. In a single-choice poll the percentages add up to 100. In
a multiple-choice poll each percentage is the share of voters who picked that
answer, so together they can add up to more than 100.

**Votes are not anonymous.** Anyone who can read the conversation sees who
chose what, the same way they see who wrote each post. That suits a household
or a group of friends; if a question needs secret ballots, ask it elsewhere.

## Asking who's coming

Open **Ask who's coming** and fill in:

- **When**: the date and time of the event, in your display time zone.
- **Where (optional)**: up to 160 characters.
- **Respond by (optional)**: a deadline for answers, no later than the event.

The time appears beside the conversation title and at the top of the
conversation. Everyone sees it in their own display time zone, which they set
under **Your account**.

Members answer **Yes**, **Maybe** or **No** and can change their answer. With
Yes they can add up to 10 guests. The summary counts people and guests, such as
"6 coming, 2 maybe, 1 not coming", and lists everyone's names, with guests
shown as "(+2)". Answers close at the respond-by time, or when the event starts
if there is no respond-by time.

Answers are not private either: anyone who can read the conversation sees
who is coming.

## Who can take part

Polls and events follow the conversation's own rules:

- You can see a poll or an event only if you can read the conversation.
- You can vote or answer only if you can post in the conversation. Read-only
  members, visitors and suspended members see the results without the forms.
- An archived board pauses voting, answering and closing until an owner
  restores it.
- Personal mode limits everything to owners, as usual.

When an owner removes a conversation's opening post, its poll and event go
with it. Deleting a board deletes its polls, events, votes and answers.

## Without JavaScript

Voting and answering are ordinary forms and work with JavaScript turned off.
With JavaScript on, open pages refresh the results and the headcount every 30
seconds, so you see other people's answers arrive. Refresh the page to see them
without JavaScript.

## In the terminal

The [SSH reader](ssh.md) shows the poll results and the headcount at the top
of a conversation. Vote and answer in the browser.

## Your data

Votes and answers are part of the community's data:

- An account archive includes the polls and events you started or answered,
  with your own votes and answers only. For conversations you can no longer
  read, it keeps your vote or answer but leaves out the question, choices,
  time and place.
- A community archive includes every poll, vote, event and answer, with
  member names.
- Automatic and manual backups copy the whole database, so they include polls
  and events, and restoring a backup brings them back.
- Deleting your account removes your votes and answers, and the polls and
  events you started.

See [data portability](data-portability.md) for the archive format.
