# γ-secretase substrates: semagacestat peptide proteomics (2019-2020)

Analysis by Mark Fiers (De Strooper lab, VIB-KU Leuven), August 2019 – July 2020, for
Peng Fei Hou's γ-secretase substrate project.

## Experiment
Cells treated with the γ-secretase inhibitor semagacestat were compared with untreated controls
by label-free peptide mass spectrometry at the University of Dundee (Andrew Howden). Samples are
named `AH-PostHiPPR_0-*` (control) and `AH-PostHiPPR_90-*` (semagacestat), 13 per condition in
the first run. Three biological replicate runs followed (`BR1`-`BR3`, intensity and LFQ), plus a
further run in June 2020.

When γ-secretase is blocked, its substrates are no longer cleaved inside the membrane, so their
membrane-bound C-terminal fragments accumulate. The analysis looks for exactly that signature.

## Analysis
`sema2.py` (run through the `Makefile`) does the following for every protein:
1. maps the measured peptides onto the UniProt sequence;
2. takes the last transmembrane helix as the expected cleavage site;
3. tests whether peptides on the C-terminal side rise with semagacestat. It uses a regression of
   the inhibitor/control ratio on peptide position, and tests for a bimodal peptide distribution;
4. repeats this for each run, with and without LFQ, under three normalisations.

`191105_rank_scores.ipynb` then ranks the proteins (score tables, random forest), and per-protein
peptide plots show the evidence.

## ELN and backup
- ELN: project **PH-G-SECSI-FAD-MG**, study *Backup of old project (2019-2020)* (413128),
  experiment **Data backup** (2020081). Linked in `mus.cfg` on 2026-11-25.
- Data project: **Hou2019**.

## Related publication
Probably: Hou P, Zielonka M, Serneels L, ..., Fiers M, Mancuso R, Howden AJM, De Strooper B.
*The γ-secretase substrate proteome and its role in cell signaling regulation.* Mol Cell 2023;
83(22):4106-4122. doi:[10.1016/j.molcel.2023.10.029](https://doi.org/10.1016/j.molcel.2023.10.029).
The files themselves do not name the paper.

## Contents
| path | what |
|---|---|
| `raw_data_from_Dundee/` | peptide tables from Dundee (first run `.xlsx`, three replicate runs `.tsv`) and `prep_raw*.ipynb`, which split them into per-run tables |
| `peptides_june_2020/` | the June 2020 run (`peptides.txt`) |
| `sema2.py`, `Makefile` | the scoring pipeline (`make calc`, `make collect`) |
| `collect_*.pkl`, `allscores_*.xls` | per-protein scores per run (`full_1`-`3`, `test`, `_lfq`); Excel exports |
| `191105_rank_scores.ipynb` | ranking of candidate substrates |
| `plots/`, `plot2/`, `topscore_images/` | per-protein peptide plots and top-score summaries |
| `LookAtPengFeiData*.ipynb`, `filter_for_pengfei.ipynb`, `get_proteins.ipynb` | exploration, UniProt/BioMart annotation, protein lists for Peng Fei |
| `1911_swissprot.tab.gz`, `1911_trembl.tab.gz`, `uniprot_sprot.tmdm.tsv`, `biomart_hmm.tab.gz`, `mart_export.txt.gz` | UniProt and BioMart downloads (November 2019), including transmembrane annotation |
| `pdata/` | empty per-protein cache files |

Six truncated genome FASTA copies (Ensembl r95, unrelated to this project) were removed on 2026-11-25.

People: Mark Fiers (analysis), Peng Fei Hou (project), Andrew Howden (University of Dundee, mass spectrometry), Bart De Strooper (PI).