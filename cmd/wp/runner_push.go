package main

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
)

// errOnBranch is pushMoved finding nothing left to push: the moved branch
// already has the round's changes.
var errOnBranch = errors.New("the branch already has the round's changes")

// pushMoved is what a round does when the forge refuses its push because
// the branch moved while it ran (a person's session pushed, a merge of the
// base landed): the branch is fetched, the round's own commits (baseSHA..HEAD)
// are rebased onto its new tip, and the push is made once more. Dropping the
// round's work instead cost 6 of 237 rounds in #520 to #618 (WP-1914). A
// refusal for another reason, and a rebase that conflicts, are returned as
// they are. Protected files are checked again on the new range: a file the
// round never changed isn't the agent's to change.
func (p *runnerProc) pushMoved(ctx context.Context, run *jobRun, bare, work string, env []string, in agentJob, baseSHA, rebaseFrom string, files []string, result map[string]any, pushErr error) error {
	if !strings.Contains(pushErr.Error(), "[rejected]") {
		return pushErr
	}
	if rebaseFrom == "" {
		rebaseFrom = baseSHA
	}
	ref := "refs/heads/" + in.Branch
	remote := "refs/remotes/origin/" + in.Branch
	if _, err := p.gitIn(ctx, work, nil, env, "fetch", "--quiet", "origin", "+"+ref+":"+remote); err != nil {
		return pushErr
	}
	tip, err := p.gitIn(ctx, work, nil, env, "rev-parse", "--verify", remote+"^{commit}")
	if err != nil || tip == baseSHA {
		return pushErr
	}
	rebaseOnto := tip
	mergedBaseIntoTip := ""
	if rebaseFrom != baseSHA {
		// rebaseFrom is the clean pre-round merge of a target commit (its
		// second parent) into baseSHA. The agent developed and tested its
		// commits on top of that target commit, so ensure tip contains it
		// before rebasing rebaseFrom..HEAD:
		//   - If tip already contains targetParent, rebase directly onto tip.
		//   - Otherwise, build a clean merge of targetParent onto tip first and
		//     rebase onto that merge commit. If tip conflicts with targetParent,
		//     refuse to push so we never drop Target commits the agent's changes
		//     were built on.
		targetParent, terr := p.git(ctx, work, "rev-parse", "--verify", rebaseFrom+"^2^{commit}")
		if terr != nil || strings.TrimSpace(targetParent) == "" {
			return fmt.Errorf("%s moved while the round ran and its pre-round merge parent could not be read: %v", in.Branch, terr)
		}
		targetParent = strings.TrimSpace(targetParent)
		if _, aerr := p.git(ctx, work, "merge-base", "--is-ancestor", targetParent, tip); aerr != nil {
			branchLabel := orStr(in.Branch, in.Base)
			targetRef := orStr(in.Target, targetParent[:min(len(targetParent), 12)])
			mergeSHA, merr := p.cleanMergeCommitOnto(ctx, work, tip, targetParent, targetRef, branchLabel)
			if merr != nil {
				return fmt.Errorf("%s moved while the round ran and %s cannot be cleanly merged onto the new tip %s: %v",
					in.Branch, targetRef, tip[:min(len(tip), 12)], merr)
			}
			rebaseOnto = mergeSHA
			mergedBaseIntoTip = targetParent
		}
	}
	fmt.Fprintf(run.out, "%s moved while the round ran; rebasing its commits onto %s\n", in.Branch, tip[:min(len(tip), 12)])
	if _, err := p.gitIn(ctx, work, nil, env, append(p.gitIdentity(ctx, work), "rebase", "--quiet", "--onto", rebaseOnto, rebaseFrom)...); err != nil {
		_, _ = p.gitIn(ctx, work, nil, env, "rebase", "--abort")
		return fmt.Errorf("%s moved while the round ran and its commits don't rebase onto the new tip: %v", in.Branch, err)
	}
	heldPatch, _ := result["held_patch"].(string)
	revs, err := p.git(ctx, work, "rev-list", "--reverse", rebaseOnto+"..HEAD")
	if err != nil {
		return err
	}
	commits := strings.Fields(revs)
	if len(commits) == 0 {
		if heldPatch != "" {
			// A held protected-file patch was computed against rebaseFrom
			// (which includes targetParent). If we merged targetParent onto
			// tip (rebaseOnto != tip), push rebaseOnto as long as heldPatch
			// still applies cleanly to it so execPatch can apply heldPatch on
			// the forge tip. Otherwise verify heldPatch still applies to tip.
			if _, aerr := p.gitIn(ctx, work, []byte(heldPatch), nil, "apply", "--check", "--binary", "-"); aerr != nil {
				return fmt.Errorf("%s moved while the round ran and the held protected-file change no longer applies cleanly: %v", in.Branch, aerr)
			}
			if rebaseOnto != tip {
				if _, perr := p.gitIn(ctx, work, nil, env, "push", "origin", ref+":"+ref); perr != nil {
					return perr
				}
				result["commits"], result["files"], result["commit"], result["rebased"] = []string{rebaseOnto}, []string{}, rebaseOnto, true
				if mergedBaseIntoTip != "" {
					result["pre_round_merged"] = mergedBaseIntoTip
				}
				delete(result, "diff")
				if v, ok := result["pre_push"].(string); ok {
					result["pre_push"] = "not run on the pushed commits: they were rebased onto the moved branch after it (it had " + v + ")"
				}
				return nil
			}
			result["commits"], result["files"], result["rebased"] = []string{}, []string{}, true
			// Record tip as the commit held_patch was verified against so the
			// server pins verifyHeld and roundMatchesHead to tip instead of the
			// stale pre-move baseSHA once pr.HeadSHA advances.
			result["commit"] = tip
			delete(result, "diff")
			delete(result, "own_files")
			delete(result, "lines")
			delete(result, "pre_round_merged")
			return errOnBranch
		}
		// The rebase dropped every commit: the new tip has them, or the
		// same changes. Reset back to tip so we don't leave a merge-only HEAD.
		if rebaseOnto != tip {
			_, _ = p.git(ctx, work, "reset", "--hard", "--quiet", tip)
		}
		result["commits"], result["files"], result["rebased"] = []string{}, []string{}, true
		delete(result, "commit")
		delete(result, "diff")
		delete(result, "own_files")
		delete(result, "lines")
		delete(result, "pre_round_merged")
		return errOnBranch
	}
	names, err := p.gitPaths(ctx, work, "diff", "--name-only", "--no-renames", rebaseOnto+"..HEAD")
	if err != nil {
		return err
	}
	added := slices.DeleteFunc(slices.Clone(names), func(n string) bool { return slices.Contains(files, n) })
	if bad := protectedFiles(in.ProtectPaths, added); len(bad) > 0 {
		return fmt.Errorf("%s moved while the round ran, and its commits now change protected files (%s), so nothing was pushed", in.Branch, strings.Join(bad, ", "))
	}
	ownDiff, diffErr := p.git(ctx, work, "diff", rebaseOnto+"..HEAD")
	pushedHead := commits[len(commits)-1]
	if mergedBaseIntoTip != "" {
		result["pre_round_merged"] = mergedBaseIntoTip
	}
	if heldPatch != "" {
		// Do not merge a newer Target commit after holdProtected computed
		// held_patch, and verify held_patch still applies cleanly onto the
		// rebased HEAD before pushing.
		if _, aerr := p.gitIn(ctx, work, []byte(heldPatch), nil, "apply", "--check", "--binary", "-"); aerr != nil {
			return fmt.Errorf("%s moved while the round ran and the held protected-file change no longer applies cleanly: %v", in.Branch, aerr)
		}
	} else if in.MergeTarget && in.Target != "" && in.Target != in.Branch && bare != "" {
		if head, herr := p.git(ctx, work, "rev-parse", "HEAD"); herr == nil && head != "" {
			merged, merr := p.mergeTargetCleanly(ctx, run, bare, work, env, in, head)
			if merr != nil {
				return fmt.Errorf("syncing %s after rebase failed to restore clean checkout: %w", in.Target, merr)
			}
			if merged != nil {
				pushedHead = merged.mergeSHA
				result["pre_round_merged"] = merged.targetSHA
			}
		}
	}
	if _, err := p.gitIn(ctx, work, nil, env, "push", "origin", ref+":"+ref); err != nil {
		return err
	}
	result["commits"], result["files"], result["commit"], result["rebased"] = commits, names, pushedHead, true
	// The check ran before the rebase: its verdict is not on what was pushed.
	if v, ok := result["pre_push"].(string); ok {
		result["pre_push"] = "not run on the pushed commits: they were rebased onto the moved branch after it (it had " + v + ")"
	}
	if diffErr == nil {
		result["diff"] = capDiff(ownDiff, maxResultDiff)
	}
	return nil
}
