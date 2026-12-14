// Render the canonical project templates once, before packaging the Go API.
// Values are substituted in one pass by Go when a project is provisioned.
import { renderReadmeTemplate } from "../core/src/templates/project-readmes/index.ts";
import { notesWelcomeSeed, projectPlaybookSeeds, projectRecipeStarterSeeds } from "../core/src/templates/project-seeds/index.ts";

const types = ["default", "game", "trip", "social", "planner", "research", "event"];
const recipes = ["static-site", "vite-static", "astro-static"];
const vars = {
  name: "{{name}}", tagline: "{{tagline}}", owner: "{{workspace}}",
  workspaceSlug: "{{workspace}}", projectSlug: "{{slug}}", date: "{{date}}",
};
function file({ relPath: path, content, encoding }) {
  return { path, content, encoding };
}
const docs = {};
for (const type of types) {
  const projectType = type === "default" ? null : type;
  docs[type] = {};
  for (const recipe of recipes) {
    const input = { projectName: vars.name, projectType, recipe, today: vars.date };
    docs[type][recipe] = [
      { path: "README.md", content: renderReadmeTemplate(projectType, vars) },
      ...projectPlaybookSeeds(input).map(file),
      file(notesWelcomeSeed(vars.name)),
    ];
  }
}
const starters = Object.fromEntries(recipes.map((recipe) => [
  recipe, projectRecipeStarterSeeds({ projectSlug: vars.projectSlug, recipe }).map(file),
]));
process.stdout.write(JSON.stringify({ docs, starters }));
