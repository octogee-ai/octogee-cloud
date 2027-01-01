import { describe, it, expect } from 'vitest';
import {
  DEFAULT_PROJECT_RECIPE,
  PROJECT_RECIPE_IDS,
  defaultProjectRecipe,
  isProjectRecipeId,
  projectAgentConfigured,
  projectCheckoutEnabled,
  projectRepoSourceFromDoc,
  type ProjectRecipeId,
  type ProjectType,
} from './project.js';

describe('projectAgentConfigured', () => {
  it('treats any agent record as the project having its agent', () => {
    expect(projectAgentConfigured({})).toBe(true);
    expect(projectAgentConfigured({ status: 'provisioning' })).toBe(true);
    expect(projectAgentConfigured({ status: 'error', lastError: 'mint failed' })).toBe(true);
  });

  it('fails closed for a missing or malformed agent record', () => {
    expect(projectAgentConfigured(undefined)).toBe(false);
    expect(projectAgentConfigured(null)).toBe(false);
    expect(projectAgentConfigured('scoped')).toBe(false);
    expect(projectAgentConfigured([])).toBe(false);
  });
});

describe('projectCheckoutEnabled', () => {
  it.each([[undefined, true], [null, true], [true, true], [false, false]])('reads a stored %j as %s', (stored, enabled) => {
    expect(projectCheckoutEnabled(stored)).toBe(enabled);
  });
});

describe('project recipe catalog', () => {
  it('bounds the catalog to the recipes Preview and Publish can actually run', () => {
    expect(PROJECT_RECIPE_IDS).toEqual(['static-site', 'vite-static', 'astro-static']);
    expect(PROJECT_RECIPE_IDS).toContain(DEFAULT_PROJECT_RECIPE);
  });

  it.each([
    ['static-site', true], ['vite-static', true], ['astro-static', true],
    ['node-service', false], ['STATIC-SITE', false], ['', false], [null, false], [undefined, false], [42, false],
    [{ id: 'vite-static' }, false],
  ])('knows whether %j is a recipe: %s', (value, known) => {
    expect(isProjectRecipeId(value)).toBe(known);
  });
});

describe('defaultProjectRecipe', () => {
  // Typed as a total Record so a new ProjectType cannot land without choosing
  // the recipe its projects are born on.
  const startingRecipe: Record<ProjectType, ProjectRecipeId> = {
    game: 'vite-static',
    social: 'vite-static',
    planner: 'vite-static',
    trip: 'astro-static',
    research: 'astro-static',
    event: 'astro-static',
    other: 'static-site',
  };

  it.each(Object.entries(startingRecipe))('starts a %s project on %s', (projectType, recipe) => {
    expect(defaultProjectRecipe(projectType)).toBe(recipe);
  });

  it('falls back to the flat default for absent and unknown types', () => {
    expect(defaultProjectRecipe(null)).toBe(DEFAULT_PROJECT_RECIPE);
    expect(defaultProjectRecipe('web')).toBe(DEFAULT_PROJECT_RECIPE);
    expect(defaultProjectRecipe('Game')).toBe(DEFAULT_PROJECT_RECIPE);
    expect(defaultProjectRecipe('')).toBe(DEFAULT_PROJECT_RECIPE);
  });
});

describe('projectRepoSourceFromDoc', () => {
  it('drops everything but provider/owner/repo so nothing else rides into a clone', () => {
    expect(
      projectRepoSourceFromDoc({
        provider: 'github',
        owner: 'octogee-ai',
        repo: 'octogee',
        token: 'ghs_leaked',
      }),
    ).toEqual({ provider: 'github', owner: 'octogee-ai', repo: 'octogee' });
  });

  it('returns null for an absent, non-github, or incomplete repoSource', () => {
    expect(projectRepoSourceFromDoc(undefined)).toBeNull();
    expect(projectRepoSourceFromDoc(null)).toBeNull();
    expect(projectRepoSourceFromDoc('octogee-ai/octogee')).toBeNull();
    expect(projectRepoSourceFromDoc({ provider: 'gitlab', owner: 'octogee-ai', repo: 'octogee' })).toBeNull();
    expect(projectRepoSourceFromDoc({ provider: 'github', owner: 'octogee-ai' })).toBeNull();
    expect(projectRepoSourceFromDoc({ provider: 'github', owner: '', repo: 'octogee' })).toBeNull();
    expect(projectRepoSourceFromDoc({ provider: 'github', owner: 'octogee-ai', repo: '' })).toBeNull();
  });
});
