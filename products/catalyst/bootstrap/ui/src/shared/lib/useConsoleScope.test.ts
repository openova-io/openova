import { describe, expect, it } from 'vitest'
import { mayChange } from './useConsoleScope'

const developer = { loading: false, applications: { all: false, environments: ['acme-dev'] } }

describe('mayChange: the buttons the console offers a person (ACC-671)', () => {
  it.each([
    ['no record decides for the session', { loading: false }, 'acme-dev', true],
    ['an owner', { loading: false, applications: { all: true, environments: [] } }, 'acme-prod', true],
    ['a developer in his Environment', developer, 'acme-dev', true],
    ['a developer in another', developer, 'acme-prod', false],
    ['a developer where the Environment is not known', developer, '', false],
    ['a developer who installs somewhere', developer, undefined, true],
    ['a reader', { loading: false, applications: { all: false, environments: [] } }, undefined, false],
    ['a session that is not known yet', { loading: true }, undefined, false],
  ])('%s', (_, scope, environment, want) => {
    expect(mayChange(scope, environment)).toBe(want)
  })
})
