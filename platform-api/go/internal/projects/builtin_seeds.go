package projects

import (
	_ "embed"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
)

//go:embed starters/vite_static_package.json
var viteStaticPackageRaw string

//go:embed starters/vite_static_package_lock.json
var viteStaticPackageLockRaw string

//go:embed starters/vite_static_picomatch.json
var viteStaticPicomatchRaw string

var readmeTemplates = map[string]string{
	"default": `# {{name}}

{{tagline}}

Created by [@{{workspace}}]({{workspace}}) on {{date}}.

## What is this?

This is where **{{name}}** takes shape. Edit this file to tell visitors what you're building, why it matters, and how they can follow along.

## Next steps

- [ ] Replace this section with your own intro
- [ ] Drop a screenshot or diagram into this README
- [ ] Share the project with a friend — public projects appear in Discover
- [ ] Commit your first real code change

---

_Canvas renders this file. If you'd rather show a running app, **Publish** it and Canvas displays the live app._
`,
	"game": `# {{name}}

{{tagline}}

A game in progress by [@{{workspace}}]({{workspace}}), started {{date}}.

## The idea

Tell players what they'll do, why it's fun, and what makes it yours.

## Tech

- Engine / stack:
- Genre:
- Target platform(s):

## Next steps

- [ ] Write the one-sentence pitch above the idea section
- [ ] Add a short GIF or screenshot
- [ ] Ship a playable build and **Publish** it — Canvas switches to the live app
- [ ] Invite a playtester

---

_Canvas renders this file. Ship the game and **Publish** it, and Canvas switches to the live app automatically._
`,
	"trip": `# {{name}}

{{tagline}}

Trip plan by [@{{workspace}}]({{workspace}}). Started {{date}}.

## Overview

Where you're going, who's going with you, and what you're excited about.

## Itinerary

| Day | Where | Plan |
|-----|-------|------|
|     |       |      |

## Packing / logistics

- [ ] Flights booked
- [ ] Lodging confirmed
- [ ] Ground transport sorted
- [ ] Passports / visas valid through return date

## Next steps

- [ ] Fill in the itinerary table above
- [ ] Drop photos or maps into this README
- [ ] Share the workspace with co-travelers

---

_Canvas renders this file. Update the itinerary and everyone in the workspace sees it live._
`,
	"social": `# {{name}}

{{tagline}}

A social project by [@{{workspace}}]({{workspace}}), started {{date}}.

## What it's about

Describe the community you're gathering, what brings them together, and where it happens.

## The plan

- Who's the audience?
- What do they get from showing up?
- Where does the conversation live?

## Next steps

- [ ] Finish the three questions above
- [ ] Invite the first five people
- [ ] Post your first update to the project chat channel

---

_Canvas renders this file. Project chat lives under this project in the sidebar — a great place for a welcome post._
`,
	"planner": `# {{name}}

{{tagline}}

A planning project by [@{{workspace}}]({{workspace}}). Started {{date}}.

## Goal

What's this plan driving toward? One sentence, concrete.

## Milestones

- [ ] Milestone 1 —
- [ ] Milestone 2 —
- [ ] Milestone 3 —

## Working notes

Put ideas, open questions, decisions here. The README is the living doc.

## Next steps

- [ ] Write the goal above
- [ ] Fill in at least one milestone
- [ ] Set a rough target date

---

_Canvas renders this file. Edit freely — every commit to this repo updates the Canvas in place._
`,
	"research": `# {{name}}

{{tagline}}

A research project by [@{{workspace}}]({{workspace}}). Started {{date}}.

## The question

The one decision this project exists to make. Write it so it can be answered.

## Who it affects

- Deciding:
- Affected:
- Decision date:

## Options on the table

| Option | The case for | The case against |
|--------|--------------|------------------|
|        |              |                  |

## Next steps

- [ ] Write the question above in one sentence
- [ ] Set the decision date
- [ ] Add one note per source in notes/
- [ ] Record the decision — and its why — in DECISIONS.md

---

_Canvas renders this file. Keep the question and the options current here and everyone can see where the decision stands._
`,
	"event": `# {{name}}

{{tagline}}

An event organized by [@{{workspace}}]({{workspace}}). Started {{date}}.

## What, when, where

- **What:**
- **When:**
- **Where:**
- **Why come:**

## Run of show

| Time | What happens | Who runs it |
|------|--------------|-------------|
|      |              |             |

## Organizer checklist

- [ ] Venue or platform confirmed
- [ ] Invites sent
- [ ] Reminder scheduled
- [ ] Day-of roles assigned
- [ ] Backup plan for whatever is most likely to go wrong

## Next steps

- [ ] Fill in what, when, and where above
- [ ] **Publish** this page and share the link
- [ ] Draft the invite, reminder, and thank-you in notes/
- [ ] Write the recap after

---

_Canvas renders this file. Publish it early and update it often — the page is the answer to every question you'd otherwise repeat._
`,
}

type typeDoctrine struct {
	framing            func(string) string
	greatMeans         string
	recipeFit          map[string]string
	firstSlice         string
	craft              string
	appServicesTrigger string
	decisionAim        string
	doneLine           string
}

var recipePublishContract = map[string]string{
	"static-site":  "the `public/` folder deploys as-is, with no build step",
	"vite-static":  "`npm run build` produces `dist/`, and `dist/` is what deploys",
	"astro-static": "`npm run build` produces `dist/`, and `dist/` is what deploys",
}

var recipeDecisionClause = map[string]string{
	"static-site": `A plain public folder of HTML, CSS, and JavaScript ships with no build step
in the way.`,
	"vite-static": `Vite gives us components with a fast dev loop, and its build produces the
dist folder that ships.`,
	"astro-static": `Astro renders content pages to static HTML, and its build produces the dist
folder that ships.`,
}

var typeDoctrines = map[string]typeDoctrine{
	"game": {
		framing: func(projectName string) string {
			return fmt.Sprintf(`%s is a game, so the bar is a different bar. Nobody reads the
description. Nobody gives it a fair chance. Someone presses something, and
either it feels good or they leave.`, projectName)
		},
		greatMeans: `Great here is not scope and it is not art. It is a stranger picking it up
with no instructions, playing for two minutes, and asking to go again.
Everything else is decoration on top of that one moment.`,
		recipeFit: map[string]string{
			"static-site": `Plain HTML, CSS, and a canvas is the fastest way to get a loop on screen —
nothing between an idea and pressing a key.`,
			"vite-static": `Vite gives you a real component and asset setup with instant reloads, which
earns its keep the moment the loop has real state to keep track of.`,
			"astro-static": `Astro is built for content pages, so a game inside one is a stretch — fine
while the game is a small piece embedded on a page, worth changing the moment
the game is the page.`,
		},
		firstSlice: `One playable loop: one input, one win-or-lose moment. That is the whole
first slice.

In:

- Something the player controls.
- Something that can go wrong.
- A clear end — you won, you lost, go again.

Out, on purpose:

- Menus, title screens, settings, save slots.
- The art pass. Rectangles are fine. Rectangles that feel good are better.
- Levels two through ten. Level one has to earn them.

If it cannot be played in a browser tab in one sitting, it is not the first
slice yet.`,
		craft: `- **Input feel before graphics.** Movement, timing, and response are the
  game; art is paint on top of them. A cube that feels good beats a sprite
  that does not, every single time.
- **Playtest with a stranger, early.** Hand it over, say nothing, and watch.
  Thirty seconds of someone else's confusion teaches you more than a week of
  your own opinions.
- **Juice is cheap and huge.** A sound, a screen shake, a flash on hit, a
  number that pops. One afternoon of feedback effects does more for a game
  than a week of new features.
- **Fun in two minutes, or cut it.** Small things that are fun get bigger.
  Big things that are not fun stay that way at every size.`,
		appServicesTrigger: `For a game the trigger is a leaderboard, or saved progress that follows a
player from their laptop to their phone. Accounts start there — not at the
first pixel.`,
		decisionAim: "a loop someone can actually play in a browser",
		doneLine:    "Someone who isn't you played it — and asked to go again.",
	},
	"social": {
		framing: func(projectName string) string {
			return fmt.Sprintf(`%s is a social project: the point is people seeing each other, not
one person looking at a screen. That makes the second person the entire test.
One person alone is just a document.`, projectName)
		},
		greatMeans: `Great here is two people, on two machines, changing what the other one sees —
and one of them coming back tomorrow without being asked. Reach, polish, and
features all come after that.`,
		recipeFit: map[string]string{
			"static-site": `A plain page is enough to prove the shape — a profile and a post someone
else can open — before any framework gets a vote.`,
			"vite-static": `Vite fits the moment the page has state to track: who is signed in, what is
posted, what is visible. For something social that moment tends to arrive on
day one.`,
			"astro-static": `Astro is excellent for the parts people only read, though the genuinely
interactive parts will want a different recipe sooner than you expect.`,
		},
		firstSlice: `One profile and one post another person can see. That is it.

In:

- A person can say who they are.
- A person can put something on the page.
- A different person can open it and see it.

Out, on purpose:

- Feeds, ranking, follows, notifications, direct messages.
- Like counts, badges, streaks — anything that needs a crowd to make sense.
- Sign-up polish. That flow can be ugly while you find out if anyone posts.

Two people and one visible thing between them. Prove that first.`,
		craft: `- **Test with two browsers, side by side.** One normal window, one private
  window, two different people. Anything you have only ever seen from your own
  account is untested.
- **Decide what is visible to whom before you build it.** Write the rule in
  plain words in the decisions log — "posts are public, drafts are only mine" —
  then build to that sentence. Retrofitting privacy is the most expensive
  rewrite there is.
- **Moderation from day one, even if it is one delete button.** Somebody will
  eventually put something on your page that you do not want there. At this
  size the whole answer can be: you can delete anything, and people can delete
  their own.
- **Empty is the hardest screen.** The first person to arrive sees nothing.
  Give them something worth staying for anyway.`,
		appServicesTrigger: `For something social the trigger is real accounts and shared data, and it
arrives fast — usually with the second person. Expect it early. Still do not
build it before the first slice works with made-up people.`,
		decisionAim: "a page two people can both see",
		doneLine:    "Two different people did it to each other.",
	},
	"planner": {
		framing: func(projectName string) string {
			return fmt.Sprintf(`%s is a planner: a place to hold things in order — a list, a board,
a schedule. It lives or dies on trust. Lose something once and people stop
putting real plans in it.`, projectName)
		},
		greatMeans: `Great here is fast in, nothing lost, honest at a glance. Someone types a real
thing in five seconds, closes the tab, comes back a week later, and it is
exactly where they left it.`,
		recipeFit: map[string]string{
			"static-site": `One page plus the browser's own storage carries a planner much further than
it sounds like it will, with nothing between you and shipping.`,
			"vite-static": `A planner is state on a screen, which is exactly what Vite and a component
framework are for: lists, forms, and fast keyboard entry.`,
			"astro-static": `Astro is happiest with content that mostly sits still, so it fits a planner
that is more written plan than live tool — change the recipe when the page
becomes an app.`,
		},
		firstSlice: `One list or one board that survives a reload. That is the first slice.

In:

- Add an item with one keystroke and one word.
- See the items in a sensible order.
- Close the tab, come back, everything is still where you left it.

Out, on purpose:

- Multiple boards, projects, or workspaces.
- Drag-and-drop polish, animations, tags, filters, saved views.
- Reminders and notifications. They matter later; they hide the model now.

A list that forgets is worse than paper. Start with the not-forgetting.`,
		craft: `- **The data model is the product.** What is an item, what can it hold, what
  can it belong to. Get those three nouns right and the screens fall out of
  them. Get them wrong and every screen fights you forever.
- **Boring plus fast beats pretty.** If adding an item takes more than a
  keystroke and a word, people stop adding items — and an empty planner is a
  dead planner.
- **Local first, then sync.** Keep it in the browser until someone genuinely
  needs the same list somewhere else. That day is a decision, not an accident.
- **Undo and delete are features.** People only put real plans somewhere they
  believe they can take them back out.`,
		appServicesTrigger: `For a planner the trigger is the same list on two devices, or one list shared
with another person. Until one of those is actually asked for, the browser's
own storage is the right answer.`,
		decisionAim: "a list that stays put and is fast to type into",
		doneLine:    "Real plans went in, the tab closed, and they were still there.",
	},
	"trip": {
		framing: func(projectName string) string {
			return fmt.Sprintf(`%s is a trip: real people, real dates, real places. This page gets
read one-handed, on a phone, in a taxi, by someone who needs one fact right
now. That reader is the whole design brief.`, projectName)
		},
		greatMeans: `Great here is answering where and when in five seconds, on a small screen,
possibly with no signal. Beautiful is nice. Findable is the job.`,
		recipeFit: map[string]string{
			"static-site": `An itinerary is mostly words, dates, and links — a plain page loads instantly
on bad hotel wifi and prints without a fight.`,
			"vite-static": `Vite is more machinery than an itinerary usually needs, but it earns its
place once the plan has moving parts like day switching or filtering.`,
			"astro-static": `Astro is built for exactly this — content pages rendered to fast static HTML
— so a multi-day itinerary stays quick on a phone.`,
		},
		firstSlice: `One itinerary page that answers where and when, on a phone. That is the first
slice.

In:

- The days, in order, with real dates.
- Where you are each day, with the addresses that matter.
- The times that cannot be missed: flights, check-ins, reservations.

Out, on purpose:

- Maps, budget tracking, packing checklists, weather, currency.
- A photo gallery. Photos come after the facts are right.
- Accounts, and editing by other people.

If someone standing on a curb cannot get the answer, nothing else counts.`,
		craft: `- **Content before chrome.** A plain page with the right addresses beats a
  beautiful page with placeholders. Fill the days in before you style them.
- **Real dates and real places from day one.** "Day 1 — hotel TBD" is a
  to-do, not a plan. Placeholder text hides exactly the questions the trip
  still has open.
- **Assume no signal.** The address you need most is the one you need where
  there are no bars. A page that survives airplane mode, and prints onto one
  sheet, is a page that gets used.
- **Photos earn their place.** One picture of the unmarked door you have to
  find is worth twelve of the view.`,
		appServicesTrigger: `For a trip the trigger is your travel companions editing the plan with you,
not just reading it. Reading is a page. Editing together is an app.`,
		decisionAim: "one itinerary page that loads fast on a phone",
		doneLine:    "It answered where-and-when from a phone on the sidewalk.",
	},
	"research": {
		framing: func(projectName string) string {
			return fmt.Sprintf(`%s is a research project: the work is making one important decision
well, in writing, with the people it affects. The output is not a website. It
is a decision somebody can still stand behind six months from now.`, projectName)
		},
		greatMeans: `Great here is a decision made on time, for reasons anyone can read back, by
people who felt heard on the way. A perfect analysis nobody decided on is a
failure. A clear call with an honest why is the win.`,
		recipeFit: map[string]string{
			"static-site": `A plain page carries a short brief fine, though this kind of project grows
pages faster than you expect and will want room for them.`,
			"vite-static": `Vite is machinery a written decision rarely needs — worth it only if the
comparison itself becomes something people click through.`,
			"astro-static": `Astro is built for exactly this: pages of writing that render to fast, static
HTML, so the brief opens instantly for everyone you send it to.`,
		},
		firstSlice: `A published one-page brief: the question, the options on the table, and the
date the decision gets made. That is the first slice.

In:

- The question, in one sentence, phrased so it can be answered.
- Who it affects, and who actually decides.
- The options as they stand today, even if the list is rough.
- The decision date.

Out, on purpose:

- Finished analysis. The brief exists to start the argument, not end it.
- A recommendation. That comes after the evidence, not before.
- Design. This is words on a page you can send.

A dated question everyone can see beats a month of quiet reading.`,
		craft: `- **Frame one decision, in writing.** The question, who it affects, and when
  it gets decided. Two decisions in one project means neither gets made.
- **Evidence lands in notes, one note per source or option.** Each note says
  where it came from and what it actually claims. Anything you cannot point
  back to a source is an opinion — fine, as long as you label it as one.
- **Compare the contenders honestly on one page.** The same criteria for
  every option, and the case against your favorite written as carefully as
  the case for it. A comparison that flatters the answer you already had is
  not evidence.
- **Post short dated status reports.** Two paragraphs beat a monthly essay:
  what we learned, what changed, what is still open.
- **The decision is the deliverable.** When it is made, record it in the
  decisions log with its why — in this project the log is the point, not a
  side effect — and publish the one-page summary: the question, the call, the
  why, the date. That link is what everyone it affects gets sent.`,
		appServicesTrigger: `For research the trigger usually never comes. Pages and documents carry this
work. If the decision genuinely needs collected input — a form people fill
in, a vote you have to count — that is the moment to ask, and not before.`,
		decisionAim: "a written decision people can read back",
		doneLine: `The decision is recorded — with the why — and everyone it affects
  has the link.`,
	},
	"event": {
		framing: func(projectName string) string {
			return fmt.Sprintf(`%s is an event: a date, a place, and people deciding whether to
come. Everything in this project exists to answer questions guests would
otherwise ask you one at a time.`, projectName)
		},
		greatMeans: `Great here is a guest who knows what it is, when it is, where it is, and why
to come — from one link, without messaging you. Then the day itself runs
without you improvising.`,
		recipeFit: map[string]string{
			"static-site": `A single plain page carries the what, when, and where fine, though it will
want more room once the schedule and the recap arrive.`,
			"vite-static": `Vite is more than an event page usually needs — worth it only if guests are
doing something on the page rather than reading it.`,
			"astro-static": `Astro is built for pages like these: the event page and the schedule render
to fast, static HTML that opens on a phone at the door.`,
		},
		firstSlice: `The published event page: the date, the place, and one reason to come. A link
you can share on day one. That is the first slice.

In:

- What it is, in a sentence someone can forward to a friend.
- When: the date and the start time, unambiguous.
- Where: the address, or the platform if it is online.
- One honest reason to come.

Out, on purpose:

- The full schedule. The page goes up before the agenda exists.
- Registration, tickets, seating, dietary forms.
- Photos and branding. Being findable is worth more than being pretty.

Publish early, update often. That is the whole method.`,
		craft: `- **The page is the answer to every question you would otherwise repeat.**
  Publish it half-finished and keep updating it. "To be confirmed" on a live
  page beats a perfect page nobody has seen.
- **Write the run of show.** A schedule page with times and what happens in
  each slot: sessions, activities, food, the part where people arrive.
  Guests read it, and so do you at nine in the morning on the day.
- **Keep an organizer checklist.** Venue or platform, invites, reminders,
  day-of roles, and a backup plan for whatever is most likely to go wrong.
  Written down, it stops living in your head at 3am.
- **Draft the guest messages in notes before you need them.** The invite, the
  reminder a few days out, the thank-you after. Writing them early is how you
  find out what the page is still missing.
- **Write the recap while it is fresh.** A short page with what happened, the
  photos worth keeping, and what you would do differently. It is the first
  draft of the next one.`,
		appServicesTrigger: `For an event the trigger is collecting something from guests rather than
telling them something: sign-ups you have to count, payments, seat numbers.
A page and a message thread carry an event a long way before that.`,
		decisionAim: "a shareable page that answers what, when, and where",
		doneLine:    "A guest found where-and-when from your link without asking you.",
	},
	"default": {
		framing: func(projectName string) string {
			return fmt.Sprintf(`%s is a blank canvas — a place to figure it out. That is a real
kind of project, not a missing answer. Most things start unnamed, and the
first job is finding out what this one actually is.`, projectName)
		},
		greatMeans: `Great here is knowing more today than yesterday about what this is and who
it is for. One real person opening a link and telling you something true
beats a month of quiet building.`,
		recipeFit: map[string]string{
			"static-site": `A plain public folder is the shortest distance between an idea and a link you
can send someone.`,
			"vite-static": `Vite fits when the page has real interaction to keep track of, and gives you
a fast loop while you work out what this is.`,
			"astro-static": `Astro fits when this is mostly pages and words, and it stays fast without you
having to think about it.`,
		},
		firstSlice: `Write what this might become on the Canvas — the README in this repo, which
is this project's front page. That is the first slice.

In:

- What this might be, in your own words, however unfinished.
- Who it might be for. One person, by name, if you have one.
- The next question you need answered.

Out, on purpose:

- Features, settings, accounts, and screens for a thing with no shape yet.
- Anything you would be building because a real product would have it.

When it takes shape, ask your agent to name the type of thing this is — a
game, a social space, a planner, a trip, a research project, an event — and
adopt that type's doctrine here. Then keep going.`,
		craft: `- **Name the kind of thing this is, as soon as you can.** Ask your agent to
  help: game, social space, planner, trip, research, event, tool, shop? Each
  one carries its own hard-won doctrine. Adopt it, write it into this page,
  and keep going.
- **Name the person, not "users".** One human being who will actually open
  the link. Everything else gets easier to decide once they have a name.
- **Cut until one thing works.** Two half-things teach you nothing. One
  finished thing teaches you what to build next.
- **Ship before you are comfortable.** The feedback you are avoiding is the
  feedback you need.`,
		appServicesTrigger: `The trigger is the moment two people need to see the same thing, or something
has to survive somewhere other than the browser it was typed into. Before
that, accounts are a distraction in a nice suit.`,
		decisionAim: "a page one real person can open and react to",
	},
}

func doctrineForType(projectType string) typeDoctrine {
	if d, ok := typeDoctrines[projectType]; ok {
		return d
	}
	return typeDoctrines["default"]
}

func seedHowWeBuild(projectName, recipe string, doctrine typeDoctrine) string {
	return fmt.Sprintf(`# How we build %s

%s

Your agent reads this before working here. Change it, or ask your agent to,
and the change holds from then on.

## What great looks like here

%s

## Where we start: the %s recipe

%s starts on the **%s** recipe.
%s

The recipe is not permanent. Ask your agent to change it — your agent updates
the recipe on the project's platform record, and Preview and Publish both
follow it from then on.

## The first slice we ship

%s

## The craft

%s

## The basics

- Small steps that ship. One visible change at a time, finished before the next.
- Show, do not summarize. A link someone can click beats a status update.
- Keep the project playbook about how %s works. Use the workspace
  Platform Playbook for Octogee platform behavior and limits.
- When something should stick, write it here or in the decisions log.
  Conversations evaporate. The repo does not.

## When this project earns real app services

%s

Until then, start with local or mock data — a hard-coded list, the browser's
own storage, a file committed to this repo. That is not a shortcut. It is how
you find out whether this ever needs accounts at all.

When the trigger is real, ask your agent for an application-services plan. The
answer should be the smallest Firebase path that does the job — usually
sign-in plus a small database with its access rules written down. Never
Octogee's own platform database. And it lands in the decisions log before
anything gets wired.

## This project's defaults — edit these

- **Who it's for:** _fill in the customer_
- **The smallest real thing we ship first:** _fill it in_
- **Our proof link:** _the URL someone can open_
- **Our rhythm:** _evenings? weekends? sprints? whatever's true_
`, projectName, doctrine.framing(projectName), doctrine.greatMeans, recipe, projectName, recipe, doctrine.recipeFit[recipe], doctrine.firstSlice, doctrine.craft, projectName, doctrine.appServicesTrigger)
}

func seedWhatDoneMeans(projectName string, doctrine typeDoctrine) string {
	bar := []string{
		"- It works for a real person, not just in theory.",
		"- Every change carries a check that proves it — so once something is fixed,\n  it stays fixed.",
		"- Someone has actually seen it run. You count.",
		"- It has a preview or live link where people can reach it.",
		"- It is live when the work matters outside the workspace. Done means shipped.",
	}
	if doctrine.doneLine != "" {
		bar = append(bar, "- "+doctrine.doneLine)
	}
	return fmt.Sprintf(`# What done means

"Done" is the standard your agent builds to: the bar held on every piece
of work in %s.

%s

Tighten this list as you learn. Every line you add here is a mistake that
can't happen twice.
`, projectName, strings.Join(bar, "\n"))
}

func seedWorkingWithYourAgent(projectName string) string {
	return fmt.Sprintf(`# Working with your agent

This is how the two of you work on %s.

- Talk through what you want while it's fresh. Your agent turns it into a
  plan before any building starts — at your speed, in your words.
- Big ideas go one piece at a time. Your agent will propose the split.
- Disagree out loud. "That's not what I meant" early beats a rebuild later.
- When you decide something that should stick, say **"record a decision"** —
  it lands in this project's decisions log, and your agent honors it from
  then on.
- Stuck or curious? Ask your agent to explain what it's doing and why.
  The answer should always come back in plain language.
`, projectName)
}

func seedShippingOnGcp(projectName, recipe string) string {
	return fmt.Sprintf(`# Shipping on Octogee and Google Cloud

%s ships through Octogee's managed Google Cloud path unless the
decisions log says otherwise.

This project builds on the **%s** recipe:
%s.

## Defaults

- Merged work is ready to publish. Main is not a storage shelf.
- Every publish opens as a preview, and it goes live only after the owner
  approves it.
- The default public shape is Firebase Hosting on
  octogee-{workspaceSlug}-{projectSlug}.web.app.
- Secrets belong in the Octogee platform, never in the repo, screenshots, or chat.
- If this project needs another GCP target, ask Octo to propose the smallest
  option and record the decision before wiring it.

## Before calling it shipped

- The preview link opens.
- The owner approved the preview.
- The production link opens after approval.
- The changed path is checked by a person.
- The repo has enough context for the next session to continue without guessing.

Use the workspace Platform Playbook for how Octogee provisions workspaces,
deploys projects, and handles platform boundaries. Keep this page about this
project's shipping rules.
`, projectName, recipe, recipePublishContract[recipe])
}

func seedDecisionsLog(projectName, recipe, today string, doctrine typeDoctrine) string {
	return fmt.Sprintf(`# Decisions — %s

Why things are the way they are in this project. One entry per decision,
newest first. Say "record a decision" and your agent adds it here — then
honors it every time it works on %s.

## %s — %s starts on the %s recipe

Why: what matters first is %s.
%s

Ask your agent to change the recipe when %s outgrows it — the
platform record is where the recipe lives, and Preview and Publish follow it
from there.

## %s — %s keeps a decisions log

Why: choices made in chat get lost. Choices written here are read by your
agent before every session in this project, forever.
`, projectName, projectName, today, projectName, recipe, doctrine.decisionAim, recipeDecisionClause[recipe], projectName, today, projectName)
}

func seedNotesWelcome(scopeName string) ProjectStarterFile {
	return ProjectStarterFile{
		Path: "notes/welcome.md",
		Content: fmt.Sprintf(`# Welcome to notes

This is a note — the scratch layer of %s. Half-formed thinking
lives here before it becomes anything official: ideas, open questions,
drafts you want another set of eyes on. Everyone in %s sees the
same notes, and so does your agent.

When a note hardens into something real, promote it — ask your agent to
move it into the decisions log or the playbook — and then delete the note.
Notes that go nowhere just get deleted. That's the point of scratch.

Delete this one whenever you're ready.
`, scopeName, scopeName),
	}
}

func viteStarterFiles() []ProjectStarterFile {
	var lock struct {
		Packages map[string]struct {
			Resolved string `json:"resolved"`
		} `json:"packages"`
	}
	if err := json.Unmarshal([]byte(viteStaticPackageLockRaw), &lock); err != nil {
		panic(err)
	}
	var archive struct {
		Base64 string `json:"base64"`
	}
	if err := json.Unmarshal([]byte(viteStaticPicomatchRaw), &archive); err != nil {
		panic(err)
	}
	picomatchPath := strings.TrimPrefix(lock.Packages["node_modules/picomatch"].Resolved, "file:")
	pkgContent := strings.Replace(viteStaticPackageRaw, `"name": "octogee-vite-starter"`, `"name": "{{slug}}"`, 1)
	if !strings.HasSuffix(pkgContent, "\n") {
		pkgContent += "\n"
	}
	lockContent := strings.ReplaceAll(viteStaticPackageLockRaw, `"name": "octogee-vite-starter"`, `"name": "{{slug}}"`)
	if !strings.HasSuffix(lockContent, "\n") {
		lockContent += "\n"
	}
	return []ProjectStarterFile{
		{Path: "package.json", Content: pkgContent},
		{Path: "package-lock.json", Content: lockContent},
		{Path: picomatchPath, Content: archive.Base64, Encoding: "base64"},
	}
}

var (
	builtInSeedCatalogOnce sync.Once
	builtInSeedCatalogVal  *SeedCatalog
)

func BuiltInSeedCatalog() *SeedCatalog {
	builtInSeedCatalogOnce.Do(func() {
		types := []string{"default", "game", "trip", "social", "planner", "research", "event"}
		recipes := []string{"static-site", "vite-static", "astro-static"}
		docs := make(map[string]map[string][]ProjectStarterFile, len(types))
		for _, kind := range types {
			doctrine := doctrineForType(kind)
			readme := readmeTemplates[kind]
			docs[kind] = make(map[string][]ProjectStarterFile, len(recipes))
			for _, recipe := range recipes {
				docs[kind][recipe] = []ProjectStarterFile{
					{Path: "README.md", Content: readme},
					{Path: "runbook/how-we-build.md", Content: seedHowWeBuild("{{name}}", recipe, doctrine)},
					{Path: "runbook/what-done-means.md", Content: seedWhatDoneMeans("{{name}}", doctrine)},
					{Path: "runbook/working-with-your-agent.md", Content: seedWorkingWithYourAgent("{{name}}")},
					{Path: "runbook/shipping-on-gcp.md", Content: seedShippingOnGcp("{{name}}", recipe)},
					{Path: "DECISIONS.md", Content: seedDecisionsLog("{{name}}", recipe, "{{date}}", doctrine)},
					seedNotesWelcome("{{name}}"),
				}
			}
		}
		starters := map[string][]ProjectStarterFile{
			"static-site":  {},
			"vite-static":  viteStarterFiles(),
			"astro-static": {},
		}
		builtInSeedCatalogVal = &SeedCatalog{Docs: docs, Starters: starters}
	})
	return builtInSeedCatalogVal
}
